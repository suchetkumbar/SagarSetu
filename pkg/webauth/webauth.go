// Package webauth implements moderator login for moderation-web: OIDC
// authorization-code flow with PKCE against Keycloak, an HMAC-signed session
// cookie, CSRF tokens, and role checks.
//
// The session cookie holds only the subject, display name, roles, expiry and
// a CSRF secret, authenticated (not encrypted) with SESSION_KEY. It contains
// nothing that a moderator shouldn't be able to see about themselves. No
// server-side session store is needed, so any replica can serve any request.
package webauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Session is the authenticated moderator.
type Session struct {
	Subject string   `json:"sub"`
	Name    string   `json:"name"`
	Roles   []string `json:"roles"`
	Expires int64    `json:"exp"`
	CSRF    string   `json:"csrf"`
}

// HasRole reports whether the session carries role r.
func (s *Session) HasRole(r string) bool {
	for _, x := range s.Roles {
		if x == r {
			return true
		}
	}
	return false
}

// Config wires the OIDC client.
type Config struct {
	// IssuerURL is the public issuer, as it appears in tokens and to browsers
	// (e.g. http://localhost:8180/realms/sagarsetu).
	IssuerURL string
	// DiscoveryURL is where this service fetches the discovery document from
	// inside the cluster (e.g. http://keycloak:8080/realms/sagarsetu). It may
	// differ from IssuerURL, because the browser and the pod reach Keycloak
	// at different addresses.
	DiscoveryURL string
	ClientID     string
	ClientSecret string
	PublicURL    string // e.g. http://localhost:8088 (redirect base)
	SessionKey   []byte // >= 32 bytes
	SessionTTL   time.Duration
	RequiredRole string // e.g. "moderator"; "admin" always qualifies too
}

// Auth is the login machinery.
type Auth struct {
	cfg      Config
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	secure   bool
}

const (
	sessionCookie = "ss_session"
	stateCookie   = "ss_oidc"
)

// New discovers the provider. Call it lazily (see Lazy), because Keycloak
// may still be starting when the service boots.
func New(ctx context.Context, cfg Config) (*Auth, error) {
	if len(cfg.SessionKey) < 32 {
		return nil, errors.New("webauth: SESSION_KEY must be at least 32 bytes")
	}
	discovery := cfg.DiscoveryURL
	if discovery == "" {
		discovery = cfg.IssuerURL
	}
	if discovery != cfg.IssuerURL {
		ctx = oidc.InsecureIssuerURLContext(ctx, cfg.IssuerURL)
	}
	provider, err := oidc.NewProvider(ctx, discovery)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	return &Auth{
		cfg: cfg,
		oauth: &oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
			Endpoint:    provider.Endpoint(),
			RedirectURL: strings.TrimRight(cfg.PublicURL, "/") + "/auth/callback",
			Scopes:      []string{oidc.ScopeOpenID, "profile", "roles"},
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		secure:   strings.HasPrefix(cfg.PublicURL, "https://"),
	}, nil
}

// ---------- signed cookies ----------

func (a *Auth) sign(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	m := hmac.New(sha256.New, a.cfg.SessionKey)
	m.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

func (a *Auth) verify(value string, v any) error {
	payload, sig, ok := strings.Cut(value, ".")
	if !ok {
		return errors.New("malformed cookie")
	}
	m := hmac.New(sha256.New, a.cfg.SessionKey)
	m.Write([]byte(payload))
	want := m.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, want) {
		return errors.New("bad cookie signature")
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (a *Auth) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	// Secure follows PUBLIC_URL: true for any https deployment; false only for
	// the http://localhost dev setup, where browsers would drop Secure cookies.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is set for every https deployment (see above)
		Name: name, Value: value, Path: "/", HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(maxAge.Seconds()),
	})
}

// SessionFrom returns the valid session on r, or nil.
func (a *Auth) SessionFrom(r *http.Request) *Session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	var s Session
	if a.verify(c.Value, &s) != nil || time.Now().Unix() > s.Expires {
		return nil
	}
	return &s
}

// ---------- login flow ----------

type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"` // PKCE code verifier
	Return   string `json:"r"`
	Expires  int64  `json:"e"`
}

func random() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Login starts the authorization-code + PKCE flow.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	ret := sanitizeReturn(r.URL.Query().Get("return"))
	st := loginState{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(), Return: ret, Expires: time.Now().Add(10 * time.Minute).Unix()}
	v, err := a.sign(st)
	if err != nil {
		http.Error(w, "login failed", http.StatusInternalServerError)
		return
	}
	a.setCookie(w, stateCookie, v, 10*time.Minute)
	http.Redirect(w, r, a.oauth.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

// sanitizeReturn allows only same-site relative paths after login (no open redirects).
func sanitizeReturn(ret string) string {
	if !strings.HasPrefix(ret, "/") || strings.HasPrefix(ret, "//") || strings.HasPrefix(ret, "/\\") {
		return "/"
	}
	return ret
}

// Callback completes login and sets the session.
func (a *Auth) Callback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(stateCookie)
	var st loginState
	if err != nil || a.verify(c.Value, &st) != nil || time.Now().Unix() > st.Expires {
		http.Error(w, "login expired, try again", http.StatusBadRequest)
		return
	}
	a.setCookie(w, stateCookie, "", -time.Second)
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(st.State)) != 1 {
		http.Error(w, "state mismatch", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		http.Error(w, "login refused: "+e, http.StatusForbidden)
		return
	}
	tok, err := a.oauth.Exchange(r.Context(), r.URL.Query().Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		http.Error(w, "token exchange failed", http.StatusBadGateway)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := a.verifier.Verify(r.Context(), raw)
	if err != nil || idt.Nonce != st.Nonce {
		http.Error(w, "invalid ID token", http.StatusUnauthorized)
		return
	}
	var claims struct {
		Name     string   `json:"name"`
		Username string   `json:"preferred_username"`
		Roles    []string `json:"roles"`
	}
	if err := idt.Claims(&claims); err != nil {
		http.Error(w, "invalid claims", http.StatusUnauthorized)
		return
	}
	s := Session{Subject: idt.Subject, Name: firstNonEmpty(claims.Name, claims.Username), Roles: claims.Roles,
		Expires: time.Now().Add(a.cfg.SessionTTL).Unix(), CSRF: random()}
	if !s.HasRole(a.cfg.RequiredRole) && !s.HasRole("admin") {
		http.Error(w, "your account does not have the moderator role", http.StatusForbidden)
		return
	}
	v, err := a.sign(s)
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	a.setCookie(w, sessionCookie, v, a.cfg.SessionTTL)
	http.Redirect(w, r, st.Return, http.StatusFound)
}

// Logout clears the local session (POST, CSRF-protected by the caller).
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	a.setCookie(w, sessionCookie, "", -time.Second)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- middleware ----------

type ctxKey struct{}

// Current returns the session placed by Require.
func Current(ctx context.Context) *Session {
	s, _ := ctx.Value(ctxKey{}).(*Session)
	return s
}

// Require redirects browsers without a session to login and, for unsafe
// methods, enforces a CSRF token (form field "csrf" or X-CSRF-Token header).
// SameSite=Lax already blocks most cross-site POSTs; the token is the second
// layer.
func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := a.SessionFrom(r)
		if s == nil {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?return="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
				return
			}
			http.Error(w, "not logged in", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			tok := r.Header.Get("X-CSRF-Token")
			if tok == "" {
				tok = r.PostFormValue("csrf")
			}
			if subtle.ConstantTimeCompare([]byte(tok), []byte(s.CSRF)) != 1 {
				http.Error(w, "invalid CSRF token", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
	})
}

// IssueTestSession signs a session (tests only; no OIDC round trip).
func (a *Auth) IssueTestSession(s Session) (*http.Cookie, error) {
	v, err := a.sign(s)
	if err != nil {
		return nil, err
	}
	return &http.Cookie{Name: sessionCookie, Value: v, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}, nil
}

// NewForTest builds an Auth without OIDC discovery.
func NewForTest(key []byte) *Auth {
	return &Auth{cfg: Config{SessionKey: key, RequiredRole: "moderator", SessionTTL: time.Hour}}
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
