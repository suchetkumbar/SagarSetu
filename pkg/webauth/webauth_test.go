package webauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var key = []byte("0123456789abcdef0123456789abcdef")

func protected(a *Auth) http.Handler {
	return a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello " + Current(r.Context()).Name))
	}))
}

func session(t *testing.T, a *Auth, s Session) *http.Cookie {
	t.Helper()
	c, err := a.IssueTestSession(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func valid() Session {
	return Session{Subject: "sub-1", Name: "Asha", Roles: []string{"moderator"}, Expires: time.Now().Add(time.Hour).Unix(), CSRF: "tok"}
}

func TestNoSessionRedirectsToLoginWithReturn(t *testing.T) {
	a := NewForTest(key)
	rec := httptest.NewRecorder()
	protected(a).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/incidents/x", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?return=%2Fincidents%2Fx" {
		t.Fatalf("got %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestValidSessionPasses(t *testing.T) {
	a := NewForTest(key)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(session(t, a, valid()))
	rec := httptest.NewRecorder()
	protected(a).ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "hello Asha" {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
}

func TestForgedExpiredAndForeignSessionsAreRejected(t *testing.T) {
	a := NewForTest(key)
	other := NewForTest([]byte("ffffffffffffffffffffffffffffffff"))

	expired := valid()
	expired.Expires = time.Now().Add(-time.Minute).Unix()
	cases := map[string]*http.Cookie{
		"expired":   session(t, a, expired),
		"other key": session(t, other, valid()),
		"tampered":  func() *http.Cookie { c := session(t, a, valid()); c.Value = "x" + c.Value; return c }(),
		"garbage":   {Name: sessionCookie, Value: "not-a-session"},
		"payload swap": func() *http.Cookie {
			c := session(t, a, valid())
			p, s, _ := strings.Cut(c.Value, ".")
			_ = p
			c.Value = "eyJzdWIiOiJhZG1pbiJ9." + s
			return c
		}(),
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.AddCookie(c)
			rec := httptest.NewRecorder()
			protected(a).ServeHTTP(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("must be treated as logged out, got %d", rec.Code)
			}
		})
	}
}

func TestPostRequiresCSRFToken(t *testing.T) {
	a := NewForTest(key)
	for _, tc := range []struct {
		token string
		code  int
	}{{"", 403}, {"wrong", 403}, {"tok", 200}} {
		form := url.Values{"csrf": {tc.token}}
		req := httptest.NewRequest(http.MethodPost, "/incidents/x/verify", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(session(t, a, valid()))
		rec := httptest.NewRecorder()
		protected(a).ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("csrf=%q: want %d, got %d", tc.token, tc.code, rec.Code)
		}
	}
}

func TestLoginRejectsOpenRedirects(t *testing.T) {
	for _, bad := range []string{"https://evil.example", "//evil.example", "javascript:alert(1)"} {
		st := sanitizeReturn(bad)
		if st != "/" {
			t.Errorf("return %q must be replaced with /, got %q", bad, st)
		}
	}
	if sanitizeReturn("/incidents/1?x=2") != "/incidents/1?x=2" {
		t.Error("local paths must be kept")
	}
}
