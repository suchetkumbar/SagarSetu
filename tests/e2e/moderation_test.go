//go:build e2e

// Package e2e drives the running local stack the way a browser would. It
// needs `task dev` (or equivalent port-forwards): moderation-web on
// localhost:8088, Keycloak on localhost:8180, api on localhost:8090.
//
//	task e2e:moderation
package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"sagarsetu/pkg/client"
)

// moderatorPassword reads MODERATOR_PASSWORD, or MODERATOR_PASSWORD_B64 as
// the Kubernetes secret stores it (Task passes it through undecoded, since
// Windows has no base64 tool).
func moderatorPassword() string {
	if p := os.Getenv("MODERATOR_PASSWORD"); p != "" {
		return p
	}
	b, _ := base64.StdEncoding.DecodeString(os.Getenv("MODERATOR_PASSWORD_B64"))
	return string(b)
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var (
	consoleURL = env("CONSOLE_URL", "http://localhost:8088")
	apiURL     = env("API_URL", "http://localhost:8090")
)

type browser struct {
	t  *testing.T
	hc *http.Client
}

func newBrowser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

func (b *browser) get(u string) (*http.Response, string) {
	b.t.Helper()
	resp, err := b.hc.Get(u)
	if err != nil {
		b.t.Fatalf("GET %s: %v", u, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

func (b *browser) post(u string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	resp, err := b.hc.PostForm(u, form)
	if err != nil {
		b.t.Fatalf("POST %s: %v", u, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

var (
	formAction = regexp.MustCompile(`<form[^>]+id="kc-form-login"[^>]+action="([^"]+)"`)
	csrfField  = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
)

// login runs the full OIDC authorization-code + PKCE flow through Keycloak's real login page.
func (b *browser) login(username, password string) string {
	b.t.Helper()
	resp, page := b.get(consoleURL + "/")
	if !strings.Contains(resp.Request.URL.Host, "8180") {
		b.t.Fatalf("expected redirect to Keycloak, ended at %s", resp.Request.URL)
	}
	q := resp.Request.URL.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" {
		b.t.Fatalf("authorization request must use PKCE S256 and a nonce: %s", resp.Request.URL)
	}
	m := formAction.FindStringSubmatch(page)
	if m == nil {
		b.t.Fatalf("Keycloak login form not found")
	}
	resp, page = b.post(html.UnescapeString(m[1]), url.Values{"username": {username}, "password": {password}, "credentialId": {""}})
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Request.URL.String(), consoleURL) {
		b.t.Fatalf("login did not land back on the console (status %d, url %s)", resp.StatusCode, resp.Request.URL)
	}
	return page
}

func TestModeratorLoginVerifyAndAlert(t *testing.T) {
	password := moderatorPassword()
	if password == "" {
		t.Skip("MODERATOR_PASSWORD not set (task e2e:moderation sets it from the cluster secret)")
	}

	// Unauthenticated: pages and tiles redirect to login, actions are refused.
	anon := newBrowser(t)
	anon.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if resp, _ := anon.get(consoleURL + "/tiles/incidents_map/0/0/0"); resp.StatusCode != http.StatusFound {
		t.Fatalf("tiles must require login, got %d", resp.StatusCode)
	}
	if resp, _ := anon.post(consoleURL+"/incidents/00000000-0000-0000-0000-000000000000/verify", url.Values{}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous POST must be refused, got %d", resp.StatusCode)
	}

	// Seed a fresh incident: 5 phones report the same flooding.
	// A random spot along the east coast per run, so reruns never join an
	// earlier run's incident (anything within 3 km and 6 h would, correctly).
	lat := 9.0 + rand.Float64()*10 // 9N..19N
	lon := 79.8 + rand.Float64()*0.5
	marker := fmt.Sprintf("e2e-moderation-%d", time.Now().UnixNano())
	for i := 0; i < 5; i++ {
		c, _ := client.New(apiURL, "")
		r := c.NewReport("coastal_flooding", 4, lat+float64(i)*0.0003, lon)
		r.Note = fmt.Sprintf("%s report %d", marker, i)
		s, _ := c.Sign(r)
		if resp, err := c.Submit(context.Background(), s); err != nil || resp.Status != 202 {
			t.Fatalf("seed report: %v %+v", err, resp)
		}
	}

	b := newBrowser(t)
	page := b.login("moderator.dev", password)
	if !strings.Contains(page, "Incidents to review") || !strings.Contains(page, "Dev Moderator") {
		t.Fatal("queue page or moderator name missing after login")
	}

	// Find our incident in the queue (it may take a few seconds to cluster).
	var incidentURL string
	idRe := regexp.MustCompile(`href="(/incidents/[0-9a-f-]{36})"`)
	deadline := time.Now().Add(60 * time.Second)
	for incidentURL == "" && time.Now().Before(deadline) {
		resp, rows := b.get(consoleURL + "/queue/rows")
		ids := idRe.FindAllStringSubmatch(rows, -1)
		if len(ids) == 0 {
			t.Logf("queue rows: status %d, url %s, %d bytes: %s", resp.StatusCode, resp.Request.URL, len(rows), snippet(rows))
		}
		for _, m := range ids {
			dresp, detail := b.get(consoleURL + m[1])
			if dresp.StatusCode != 200 {
				t.Logf("incident page %s: status %d: %s", m[1], dresp.StatusCode, snippet(detail))
			}
			if strings.Contains(detail, marker) && strings.Contains(detail, "5 from 5 phones") {
				incidentURL = m[1]
				break
			}
		}
		if incidentURL == "" {
			time.Sleep(2 * time.Second)
		}
	}
	if incidentURL == "" {
		t.Fatal("seeded incident never appeared in the queue")
	}

	// Map tiles through the console proxy (authenticated).
	if resp, _ := b.get(consoleURL + "/tiles/incidents_map/0/0/0"); resp.StatusCode != 200 && resp.StatusCode != 204 {
		t.Fatalf("tile proxy: %d", resp.StatusCode)
	}

	_, detail := b.get(consoleURL + incidentURL)
	csrf := csrfField.FindStringSubmatch(detail)
	if csrf == nil {
		t.Fatal("no CSRF token on incident page")
	}
	// A forged form (wrong token) is refused.
	b.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if resp, _ := b.post(consoleURL+incidentURL+"/verify", url.Values{"csrf": {"forged"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong CSRF token must be refused, got %d", resp.StatusCode)
	}
	b.hc.CheckRedirect = nil

	_, detail = b.post(consoleURL+incidentURL+"/verify", url.Values{"csrf": {csrf[1]}, "reason": {"e2e: confirmed"}})
	if !strings.Contains(detail, "Decision recorded") || !strings.Contains(detail, ">verified<") {
		t.Fatal("verify did not take effect")
	}
	_, detail = b.post(consoleURL+incidentURL+"/alert", url.Values{
		"csrf": {csrf[1]}, "severity": {"warning"}, "radius_km": {"8"}, "ttl_hours": {"1"},
		"msg_en": {"E2E test alert: flooding reported nearby."}, "msg_ta": {"சோதனை எச்சரிக்கை"},
	})
	if !strings.Contains(detail, "Alert issued") {
		t.Fatalf("alert not issued: %s", snippet(detail))
	}
	if !strings.Contains(detail, "e2e: confirmed") || !strings.Contains(detail, "by Dev Moderator") {
		t.Fatal("audit trail missing")
	}
	t.Logf("logged in via Keycloak (PKCE), verified %s and issued an alert", incidentURL)
}

// TestAlertReachesPhone is the Phase 2 acceptance test with real FCM. A phone
// (emulator) has registered for alerts at PHONE_LAT/PHONE_LON (see
// PushRegistrationE2ETest). We raise and verify an incident there and issue a
// 10 km alert. Expected: the phone and a nearby fake device are targeted; FCM
// accepts the phone's real token and rejects the fake one; a device 100 km
// away is not targeted at all.
func TestAlertReachesPhone(t *testing.T) {
	password := moderatorPassword()
	latS, lonS := os.Getenv("PHONE_LAT"), os.Getenv("PHONE_LON")
	if password == "" || latS == "" || lonS == "" {
		t.Skip("needs MODERATOR_PASSWORD, PHONE_LAT, PHONE_LON (task e2e:push)")
	}
	var lat, lon float64
	fmt.Sscanf(latS, "%g", &lat)
	fmt.Sscanf(lonS, "%g", &lon)
	ctx := context.Background()

	near, _ := client.New(apiURL, "")
	if code, err := near.RegisterPush(ctx, "not-a-real-fcm-token-near", lat+0.027, lon, "en"); err != nil || code != 202 { // ~3 km north
		t.Fatalf("register near fake: %d %v", code, err)
	}
	far, _ := client.New(apiURL, "")
	if code, err := far.RegisterPush(ctx, "not-a-real-fcm-token-far", lat+0.9, lon, "en"); err != nil || code != 202 { // ~100 km north
		t.Fatalf("register far fake: %d %v", code, err)
	}

	marker := fmt.Sprintf("e2e-push-%d", time.Now().UnixNano())
	for i := 0; i < 5; i++ {
		c, _ := client.New(apiURL, "")
		r := c.NewReport("abnormal_waves", 4, lat+float64(i)*0.0005, lon+0.001)
		r.Note = fmt.Sprintf("%s report %d", marker, i)
		s, _ := c.Sign(r)
		if resp, err := c.Submit(ctx, s); err != nil || resp.Status != 202 {
			t.Fatalf("seed report: %v %+v", err, resp)
		}
	}

	b := newBrowser(t)
	b.login("moderator.dev", password)
	var incidentURL string
	idRe := regexp.MustCompile(`href="(/incidents/[0-9a-f-]{36})"`)
	for deadline := time.Now().Add(60 * time.Second); incidentURL == "" && time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		_, rows := b.get(consoleURL + "/queue/rows")
		for _, m := range idRe.FindAllStringSubmatch(rows, -1) {
			if _, d := b.get(consoleURL + m[1]); strings.Contains(d, marker) {
				incidentURL = m[1]
				break
			}
		}
	}
	if incidentURL == "" {
		t.Fatal("incident never appeared")
	}
	_, detail := b.get(consoleURL + incidentURL)
	csrf := csrfField.FindStringSubmatch(detail)[1]
	b.post(consoleURL+incidentURL+"/verify", url.Values{"csrf": {csrf}, "reason": {"e2e push"}})
	_, detail = b.post(consoleURL+incidentURL+"/alert", url.Values{
		"csrf": {csrf}, "severity": {"danger"}, "radius_km": {"10"}, "ttl_hours": {"1"},
		"msg_en": {"SagarSetu test alert: abnormal waves reported near you. This is a test."},
		"msg_ta": {"சாகர்சேது சோதனை எச்சரிக்கை: உங்கள் அருகே அசாதாரண அலைகள். இது ஒரு சோதனை."},
		"msg_hi": {"सागरसेतु परीक्षण चेतावनी: आपके पास असामान्य लहरें। यह एक परीक्षण है।"},
	})
	if !strings.Contains(detail, "Alert issued") {
		t.Fatal("alert not issued")
	}

	// Alerts table: "... <td>targeted</td><td>delivered</td></tr>"
	cells := regexp.MustCompile(`<td>(\d+)</td><td>(\d+)</td></tr>`)
	var targeted, delivered string
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		_, d := b.get(consoleURL + incidentURL)
		if m := cells.FindStringSubmatch(d); m != nil {
			targeted, delivered = m[1], m[2]
			if delivered != "0" {
				break
			}
		}
	}
	if targeted != "2" || delivered != "1" {
		t.Fatalf("want 2 targeted (phone + near fake) and 1 delivered (phone; FCM rejects the fake), got %s/%s", targeted, delivered)
	}
	t.Logf("alert from %s: targeted %s (far device excluded), FCM accepted %s (the phone)", incidentURL, targeted, delivered)
}

func snippet(s string) string {
	if i := strings.Index(s, "flash"); i >= 0 {
		return s[i:min(len(s), i+300)]
	}
	return s[:min(len(s), 300)]
}
