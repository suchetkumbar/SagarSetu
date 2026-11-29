package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sagarsetu/pkg/moderation"
	"sagarsetu/pkg/webauth"
)

func testUI(t *testing.T) *ui {
	t.Helper()
	u, err := newUI(nil, nil, &lazyAuth{}, "http://martin:3000", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func render(t *testing.T, u *ui, name string, d pageData) string {
	t.Helper()
	var b bytes.Buffer
	if err := u.tmpl.ExecuteTemplate(&b, name, d); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return b.String()
}

var sess = &webauth.Session{Subject: "s", Name: "Asha", CSRF: "csrf-token-xyz"}

func detail(status string) *moderation.Detail {
	n := 3
	return &moderation.Detail{
		IncidentSummary: moderation.IncidentSummary{ID: "019b0000-0000-7000-8000-000000000001", Hazard: "coastal_flooding",
			Status: status, Reports: 20, Devices: 20, MaxSeverity: 4, Score: 7.39, Lat: 13.08, Lon: 80.27, RadiusM: 611,
			FirstAt: time.Now().Add(-time.Hour), LastAt: time.Now().Add(-5 * time.Minute)},
		Members: []moderation.MemberReport{{ID: "r", Severity: 4, ObservedAt: time.Now(), Lang: "ta",
			Note: `<script>alert("xss")</script> வெள்ளம்`, Reputation: 0.5}},
		Alerts: []moderation.AlertSummary{{ID: "a", Severity: "danger", IssuedAt: time.Now(), RadiusM: 10000, Targeted: &n, Sent: 3}},
	}
}

func TestReporterTextIsEscaped(t *testing.T) {
	out := render(t, testUI(t), "incident.html", pageData{Session: sess, Incident: detail("open")})
	if strings.Contains(out, `<script>alert("xss")</script>`) {
		t.Fatal("reporter-supplied note rendered unescaped (stored XSS)")
	}
	if !strings.Contains(out, "&lt;script&gt;") || !strings.Contains(out, "வெள்ளம்") {
		t.Fatal("note should be shown escaped, with Tamil intact")
	}
}

func TestEveryFormCarriesCSRFToken(t *testing.T) {
	for _, status := range []string{"open", "verified"} {
		out := render(t, testUI(t), "incident.html", pageData{Session: sess, Incident: detail(status)})
		forms := strings.Count(out, "<form")
		tokens := strings.Count(out, `name="csrf" value="csrf-token-xyz"`)
		if forms == 0 || forms != tokens {
			t.Fatalf("status %s: %d forms but %d CSRF fields", status, forms, tokens)
		}
	}
}

func TestActionsMatchStatus(t *testing.T) {
	u := testUI(t)
	open := render(t, u, "incident.html", pageData{Session: sess, Incident: detail("open")})
	if !strings.Contains(open, "/verify") || strings.Contains(open, "/alert") {
		t.Fatal("open incident: verify offered, alert not")
	}
	verified := render(t, u, "incident.html", pageData{Session: sess, Incident: detail("verified")})
	if strings.Contains(verified, "/verify\"") || !strings.Contains(verified, "/alert") {
		t.Fatal("verified incident: alert offered, verify not")
	}
}

func TestQueueRendersRowsAndEmptyState(t *testing.T) {
	u := testUI(t)
	empty := render(t, u, "queue.html", pageData{Session: sess})
	if !strings.Contains(empty, "No open incidents") {
		t.Fatal("empty queue message missing")
	}
	rows := render(t, u, "rows", pageData{Queue: []moderation.IncidentSummary{detail("open").IncidentSummary}})
	if !strings.Contains(rows, "Coastal flooding") || !strings.Contains(rows, "7.39") {
		t.Fatalf("row missing data: %s", rows)
	}
}

// TestTileProxyExposesOnlyIncidentLayer: the console must never proxy
// Martin's catalog or other sources (device or report locations).
func TestTileProxyExposesOnlyIncidentLayer(t *testing.T) {
	var proxied []string
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		proxied = append(proxied, r.URL.Path)
		if r.Header.Get("Cookie") != "" {
			t.Error("session cookie leaked to Martin")
		}
	}))
	defer upstream.Close()
	u, err := newUI(nil, nil, &lazyAuth{sessionsOnly: webauth.NewForTest([]byte("0123456789abcdef0123456789abcdef"))},
		upstream.URL, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	u.routes(mux)
	cookie, _ := u.auth.sessionsOnly.IssueTestSession(webauth.Session{Subject: "s", Roles: []string{"moderator"}, Expires: time.Now().Add(time.Hour).Unix(), CSRF: "c"})
	for path, want := range map[string]int{
		"/tiles/incidents_map/3/4/5": 200,
		"/tiles/catalog":             404,
		"/tiles/devices/0/0/0":       404,
		"/tiles/reports/0/0/0":       404,
		"/tiles/incidents_map/a/b/c": 404,
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s: want %d, got %d", path, want, rec.Code)
		}
	}
	if len(proxied) != 1 || proxied[0] != "/incidents_map/3/4/5" {
		t.Fatalf("only the incident tile may reach Martin, got %v", proxied)
	}
}

func TestSecurityHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	secure(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"script-src 'self'", "frame-ancestors 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q", want)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Error("inline scripts must not be allowed")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("frame and cache headers missing")
	}
}
