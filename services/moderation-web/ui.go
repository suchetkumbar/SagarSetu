package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/moderation"
	"sagarsetu/pkg/webauth"
)

type ui struct {
	pool   *pgxpool.Pool
	js     jetstream.JetStream
	auth   *lazyAuth
	tmpl   *template.Template
	martin *httputil.ReverseProxy
	log    *slog.Logger
}

var hazardLabels = map[string]string{
	"abnormal_waves": "Abnormal waves", "coastal_flooding": "Coastal flooding", "erosion": "Coastal erosion",
	"unusual_sea": "Unusual sea behaviour", "other": "Other",
}

var severityLabels = map[int]string{1: "Minor", 2: "Moderate", 3: "Severe", 4: "Danger to life"}

func newUI(pool *pgxpool.Pool, js jetstream.JetStream, auth *lazyAuth, martinURL string, log *slog.Logger) (*ui, error) {
	funcs := template.FuncMap{
		"hazard":   func(h string) string { return hazardLabels[h] },
		"severity": func(s int) string { return severityLabels[s] },
		"ago":      ago,
		"ts":       func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
		"km":       func(m float64) string { return strconv.FormatFloat(m/1000, 'f', 1, 64) },
		"score":    func(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) },
		"deref": func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		},
	}
	t, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	target, err := url.Parse(martinURL)
	if err != nil {
		return nil, err
	}
	// Rewrite (not the deprecated Director) also strips hop-by-hop and
	// client-supplied X-Forwarded-* headers.
	proxy := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, "/tiles")
		pr.Out.URL.RawPath = ""
		pr.Out.Header.Del("Cookie") // Martin never sees moderator credentials
	}}
	return &ui{pool: pool, js: js, auth: auth, tmpl: t, martin: proxy, log: log}, nil
}

func (u *ui) routes(mux *http.ServeMux) {
	static := http.StripPrefix("/static/", http.FileServerFS(mustSub(staticFS, "static")))
	mux.Handle("GET /static/", secure(cacheFor(static, 24*time.Hour)))
	mux.HandleFunc("GET /login", u.auth.login)
	mux.HandleFunc("GET /auth/callback", u.auth.callback)

	protected := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, secure(u.auth.require(h)))
	}
	protected("GET /{$}", u.queuePage)
	protected("GET /queue/rows", u.queueRows)
	protected("GET /incidents/{id}", u.incidentPage)
	protected("GET /incidents/{id}/reports.geojson", u.reportsGeoJSON)
	protected("POST /incidents/{id}/verify", u.decide(moderation.Verify))
	protected("POST /incidents/{id}/reject", u.decide(moderation.Reject))
	protected("POST /incidents/{id}/alert", u.issueAlert)
	protected("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "ss_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, //nolint:gosec // expiring cookie, no value
			SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	// Only the incident tile layer is proxied, never Martin's catalog or any
	// other source (defence in depth: Martin publishes only this view anyway).
	protected("GET /tiles/incidents_map/{z}/{x}/{y}", u.tile)
}

// tile proxies one incidents_map tile after checking the coordinates are numbers.
func (u *ui) tile(w http.ResponseWriter, r *http.Request) {
	for _, p := range []string{"z", "x", "y"} {
		if _, err := strconv.ParseUint(r.PathValue(p), 10, 32); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	u.martin.ServeHTTP(w, r)
}

func moderatorOf(r *http.Request) moderation.Moderator {
	s := webauth.Current(r.Context())
	return moderation.Moderator{Subject: s.Subject, Name: s.Name}
}

type pageData struct {
	Session  *webauth.Session
	Queue    []moderation.IncidentSummary
	Incident *moderation.Detail
	Flash    string
	Error    string
}

func (u *ui) render(w http.ResponseWriter, name string, data pageData, code int) {
	var buf bytes.Buffer
	if err := u.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		u.log.Error("template", slog.String("template", name), slog.Any("err", err))
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = buf.WriteTo(w)
}

func (u *ui) queuePage(w http.ResponseWriter, r *http.Request) {
	q, err := moderation.Queue(r.Context(), u.pool, []string{"open", "verified"}, 100)
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	u.render(w, "queue.html", pageData{Session: webauth.Current(r.Context()), Queue: q, Flash: r.URL.Query().Get("flash")}, 200)
}

func (u *ui) queueRows(w http.ResponseWriter, r *http.Request) {
	q, err := moderation.Queue(r.Context(), u.pool, []string{"open", "verified"}, 100)
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	u.render(w, "rows", pageData{Queue: q}, 200)
}

func (u *ui) incidentPage(w http.ResponseWriter, r *http.Request) {
	d, err := moderation.Get(r.Context(), u.pool, r.PathValue("id"))
	if errors.Is(err, moderation.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		u.log.Error("load incident", slog.String("incident_id", r.PathValue("id")), slog.Any("err", err))
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	u.render(w, "incident.html", pageData{Session: webauth.Current(r.Context()), Incident: d,
		Flash: r.URL.Query().Get("flash"), Error: r.URL.Query().Get("error")}, 200)
}

func (u *ui) reportsGeoJSON(w http.ResponseWriter, r *http.Request) {
	d, err := moderation.Get(r.Context(), u.pool, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	type feature struct {
		Type       string         `json:"type"`
		Geometry   map[string]any `json:"geometry"`
		Properties map[string]any `json:"properties"`
	}
	fc := struct {
		Type     string    `json:"type"`
		Features []feature `json:"features"`
	}{Type: "FeatureCollection"}
	for _, m := range d.Members {
		fc.Features = append(fc.Features, feature{
			Type:       "Feature",
			Geometry:   map[string]any{"type": "Point", "coordinates": []float64{m.Lon, m.Lat}},
			Properties: map[string]any{"severity": m.Severity, "observed": m.ObservedAt.UTC().Format(time.RFC3339)},
		})
	}
	w.Header().Set("Content-Type", "application/geo+json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(fc)
}

func (u *ui) decide(op func(ctx context.Context, pool *pgxpool.Pool, id string, mod moderation.Moderator, reason string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := op(r.Context(), u.pool, id, moderatorOf(r), strings.TrimSpace(r.PostFormValue("reason")))
		u.afterAction(w, r, id, err, "Decision recorded.")
	}
}

func (u *ui) issueAlert(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	radiusKm, _ := strconv.ParseFloat(r.PostFormValue("radius_km"), 64)
	ttlH, _ := strconv.ParseFloat(r.PostFormValue("ttl_hours"), 64)
	in := moderation.AlertInput{
		Severity: r.PostFormValue("severity"),
		Message:  map[string]string{"en": r.PostFormValue("msg_en"), "hi": r.PostFormValue("msg_hi"), "ta": r.PostFormValue("msg_ta")},
		RadiusM:  radiusKm * 1000,
		TTL:      time.Duration(ttlH * float64(time.Hour)),
	}
	alertID, err := moderation.IssueAlert(r.Context(), u.pool, u.js, id, moderatorOf(r), in)
	if err != nil && alertID != "" {
		// Saved but the fast path failed; the sweep will send it.
		u.log.Warn("alert fast-path publish failed", slog.String("alert_id", alertID), slog.Any("err", err))
		u.afterAction(w, r, id, nil, "Alert saved; delivery is starting (slow path).")
		return
	}
	u.afterAction(w, r, id, err, "Alert issued. Delivery to devices in the area has started.")
}

func (u *ui) afterAction(w http.ResponseWriter, r *http.Request, id string, err error, ok string) {
	if _, perr := uuid.Parse(id); perr != nil { // only ever redirect to a real incident path
		http.NotFound(w, r)
		return
	}
	target := "/incidents/" + url.PathEscape(id)
	switch {
	case err == nil:
		http.Redirect(w, r, target+"?flash="+url.QueryEscape(ok), http.StatusSeeOther) //nolint:gosec // relative path from a parsed UUID
	case errors.Is(err, moderation.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, moderation.ErrBadTransition), errors.Is(err, moderation.ErrInvalidAlert):
		http.Redirect(w, r, target+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther) //nolint:gosec // relative path from a parsed UUID
	default:
		u.log.Error("moderation action failed", slog.String("incident_id", id), slog.Any("err", err))
		http.Redirect(w, r, target+"?error="+url.QueryEscape("Something went wrong; nothing was changed."), http.StatusSeeOther) //nolint:gosec // relative path from a parsed UUID
	}
}

// secure sets the security headers for every console page.
//
// CSP: scripts and styles only from this origin (the vendored MapLibre
// included). The basemap comes from OpenFreeMap. MapLibre needs blob: workers
// and inline style attributes on its DOM nodes.
func secure(h http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob: https://tiles.openfreemap.org; " +
		"connect-src 'self' https://tiles.openfreemap.org; font-src 'self' https://tiles.openfreemap.org; " +
		"worker-src blob:; child-src blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", csp)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		if !strings.HasPrefix(r.URL.Path, "/static/") && !strings.HasPrefix(r.URL.Path, "/tiles/") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

func cacheFor(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(d.Seconds())))
		h.ServeHTTP(w, r)
	})
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
