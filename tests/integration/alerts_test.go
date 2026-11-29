//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/alerts"
	"sagarsetu/pkg/client"
	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/moderation"
	"sagarsetu/pkg/sealed"
	"sagarsetu/pkg/streams"
)

// testBox seals push tokens in the integration loop, like PUSH_TOKEN_KEY in the cluster.
var testBox = func() *sealed.Box {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	b, err := sealed.New(k)
	if err != nil {
		panic(err)
	}
	return b
}()

func (l *loop) startFanout(t *testing.T, p alerts.Pusher) *alerts.Fanout {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := alerts.NewFanout(l.pool, testBox, p, log, nil)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		consume.Run(ctx, l.js, consume.Options{
			Stream: streams.Alerts, Consumer: alerts.Consumer(), Handler: f.Handler(),
			Log: log, Metrics: consume.NewMetrics(prometheus.NewRegistry()), NC: l.nc,
		})
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
	return f
}

// TestVerifiedIncidentAlertsDevicesInRangeOnly is the Phase 2 acceptance
// test (backend): 20 nearby reports become one incident; a moderator verifies
// it and issues a 10 km alert; the push goes to the registered devices inside
// the area, and to none outside.
func TestVerifiedIncidentAlertsDevicesInRangeOnly(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 2)
	pusher := &alerts.FakePusher{}
	fanout := l.startFanout(t, pusher)
	ctx := context.Background()
	const lat, lon = 13.0827, 80.2707

	// Phones that registered for alerts: 3 inside 10 km, 3 outside.
	type phone struct {
		name          string
		north, east   float64 // metres from the incident
		locale        string
		shouldReceive bool
	}
	phones := []phone{
		{"harbour-1km", 1000, 0, "ta", true},
		{"village-4km", 0, 4000, "hi", true},
		{"beach-7km", -7000, 0, "en", true},
		{"town-25km", 25000, 0, "en", false},
		{"city-60km", 0, 60000, "en", false},
		{"far-300km", 300000, 0, "ta", false},
	}
	want := map[string]bool{}
	for _, p := range phones {
		c, _ := client.New(l.api.URL, "")
		la, lo := offset(lat, lon, p.north, p.east)
		token := "fcm-token-" + p.name
		if code, err := c.RegisterPush(ctx, token, la, lo, p.locale); err != nil || code != http.StatusAccepted {
			t.Fatalf("register %s: %d %v", p.name, code, err)
		}
		if p.shouldReceive {
			want[token] = true
		}
	}
	eventually(t, 30*time.Second, "push registrations stored", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM devices WHERE push_token_enc IS NOT NULL`) == len(phones), nil
	})
	if n := l.count(t, `SELECT count(*) FROM devices WHERE encode(push_token_enc, 'escape') LIKE '%fcm-token%'`); n != 0 {
		t.Fatal("push tokens must be stored sealed, never in plaintext")
	}

	// 20 reports → one incident.
	for i := 0; i < 20; i++ {
		c, _ := client.New(l.api.URL, "")
		la, lo := offset(lat, lon, float64(i*20-200), float64(200-i*20))
		submit(t, c, c.NewReport("coastal_flooding", 4, la, lo))
	}
	l.waitClustered(t, 20)
	var incidentID string
	if err := l.pool.QueryRow(ctx, `SELECT id::text FROM incidents`).Scan(&incidentID); err != nil {
		t.Fatal(err)
	}

	mod := moderation.Moderator{Subject: "kc-sub-123", Name: "Dev Moderator"}
	in := moderation.AlertInput{
		Severity: "danger", RadiusM: 10_000, TTL: 3 * time.Hour,
		Message: map[string]string{"en": "Flooding near Marina. Move inland now.", "ta": "மெரினா அருகே வெள்ளம். உடனே உள்நாட்டுக்கு செல்லவும்.", "hi": "मरीना के पास बाढ़। तुरंत अंदर की ओर जाएँ।"},
	}

	// An unverified incident can't raise an alert.
	if _, err := moderation.IssueAlert(ctx, l.pool, l.js, incidentID, mod, in); !errors.Is(err, moderation.ErrBadTransition) {
		t.Fatalf("alert on an open incident must be refused, got %v", err)
	}
	if err := moderation.Verify(ctx, l.pool, incidentID, mod, "Confirmed by harbour master"); err != nil {
		t.Fatal(err)
	}
	if err := moderation.Verify(ctx, l.pool, incidentID, mod, "again"); !errors.Is(err, moderation.ErrBadTransition) {
		t.Fatalf("double verify must be refused, got %v", err)
	}
	alertID, err := moderation.IssueAlert(ctx, l.pool, l.js, incidentID, mod, in)
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, 30*time.Second, "alert delivered", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM alert_deliveries WHERE alert_id = $1 AND state = 'sent'`, alertID) == len(want), nil
	})
	time.Sleep(time.Second) // nothing else may arrive
	got := pusher.Tokens()
	sort.Strings(got)
	if len(got) != len(want) {
		t.Fatalf("want pushes to exactly %d in-range devices, got %v", len(want), got)
	}
	for _, tok := range got {
		if !want[tok] {
			t.Fatalf("pushed to an out-of-range device: %s", tok)
		}
	}

	// Each phone gets its own language.
	for _, n := range pusher.Sent {
		switch n.Token {
		case "fcm-token-harbour-1km":
			if n.Title != "ஆபத்து: கடலோர அபாயம்" || n.Body != in.Message["ta"] {
				t.Errorf("Tamil device got %q / %q", n.Title, n.Body)
			}
		case "fcm-token-village-4km":
			if n.Body != in.Message["hi"] {
				t.Errorf("Hindi device got %q", n.Body)
			}
		case "fcm-token-beach-7km":
			if n.Title != "DANGER: coastal hazard" {
				t.Errorf("English device got %q", n.Title)
			}
		}
	}

	// Re-running the fan-out (redelivery) sends nothing new.
	if _, err := fanout.Run(ctx, alertID); err != nil {
		t.Fatal(err)
	}
	if len(pusher.Tokens()) != len(want) {
		t.Fatal("fan-out must be idempotent")
	}

	// The console's incident page data loads with members, alerts and audit trail.
	d, err := moderation.Get(ctx, l.pool, incidentID)
	if err != nil {
		t.Fatalf("moderation.Get: %v", err)
	}
	if len(d.Members) != 20 || len(d.Alerts) != 1 || len(d.Actions) != 2 || d.Alerts[0].Sent != len(want) {
		t.Fatalf("detail incomplete: reports=%d alerts=%d actions=%d", len(d.Members), len(d.Alerts), len(d.Actions))
	}

	// Reporters' reputation rose once per device; the audit trail has both actions.
	var minRep, maxRep float64
	_ = l.pool.QueryRow(ctx, `SELECT min(reputation), max(reputation) FROM devices d WHERE EXISTS (SELECT 1 FROM reports r WHERE r.device_id = d.id)`).Scan(&minRep, &maxRep)
	if minRep < 0.549 || maxRep > 0.551 {
		t.Fatalf("reporter reputation should be 0.55 after verify, got %.3f..%.3f", minRep, maxRep)
	}
	if n := l.count(t, `SELECT count(*) FROM moderation_actions WHERE incident_id = $1 AND moderator_sub = 'kc-sub-123'`, incidentID); n != 2 {
		t.Fatalf("want 2 audited actions (verify, alert), got %d", n)
	}
	t.Logf("alert %s: 3/3 in-range devices pushed (ta/hi/en), 0/3 outside", alertID)
}

// TestLostAlertEventIsSentBySweep covers the outbox safety net: an alert row
// whose NATS event never arrived is found and delivered by the sweep.
func TestLostAlertEventIsSentBySweep(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 1)
	pusher := &alerts.FakePusher{}
	fanout := alerts.NewFanout(l.pool, testBox, pusher, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ctx := context.Background()

	c, _ := client.New(l.api.URL, "")
	if code, _ := c.RegisterPush(ctx, "tok-sweep", 15.49, 73.82, "en"); code != http.StatusAccepted {
		t.Fatal("register failed")
	}
	submit(t, c, c.NewReport("erosion", 3, 15.49, 73.82))
	l.waitClustered(t, 1)
	eventually(t, 30*time.Second, "registration stored", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM devices WHERE push_token_enc IS NOT NULL`) == 1, nil
	})
	if _, err := l.pool.Exec(ctx, `UPDATE incidents SET status = 'verified'`); err != nil {
		t.Fatal(err)
	}
	// An alert committed without its event (as if the process died after the commit).
	if _, err := l.pool.Exec(ctx, `
		INSERT INTO alerts (id, incident_id, issued_by, severity, message, center, radius_m, issued_at, expires_at)
		SELECT '019b0000-0000-7000-8000-000000000001', id, 'kc', 'warning', '{"en":"Erosion"}', centroid, 5000,
		       now() - interval '2 minutes', now() + interval '1 hour' FROM incidents`); err != nil {
		t.Fatal(err)
	}
	n, err := fanout.SweepUnsent(ctx, 30*time.Second)
	if err != nil || n != 1 || len(pusher.Tokens()) != 1 {
		t.Fatalf("sweep should deliver the orphaned alert: n=%d err=%v sent=%v", n, err, pusher.Tokens())
	}
	if n, _ := fanout.SweepUnsent(ctx, 30*time.Second); n != 0 {
		t.Fatal("a fanned-out alert must not be swept again")
	}
}

// TestDeadTokensAreDropped: a token the provider calls unregistered is removed.
func TestDeadTokensAreDropped(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 1)
	pusher := &alerts.FakePusher{Fail: map[string]error{"tok-dead": alerts.ErrInvalidToken}}
	fanout := alerts.NewFanout(l.pool, testBox, pusher, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ctx := context.Background()
	dead, _ := client.New(l.api.URL, "")
	_, _ = dead.RegisterPush(ctx, "tok-dead", 19.07, 72.87, "en")
	alive, _ := client.New(l.api.URL, "")
	_, _ = alive.RegisterPush(ctx, "tok-alive", 19.07, 72.87, "en")
	submit(t, alive, alive.NewReport("abnormal_waves", 2, 19.07, 72.87))
	l.waitClustered(t, 1)
	eventually(t, 30*time.Second, "registrations", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM devices WHERE push_token_enc IS NOT NULL`) == 2, nil
	})
	var incidentID string
	_ = l.pool.QueryRow(ctx, `SELECT id::text FROM incidents`).Scan(&incidentID)
	mod := moderation.Moderator{Subject: "kc"}
	if err := moderation.Verify(ctx, l.pool, incidentID, mod, ""); err != nil {
		t.Fatal(err)
	}
	alertID, _ := moderation.IssueAlert(ctx, l.pool, l.js, incidentID, mod, moderation.AlertInput{Severity: "advisory", Message: map[string]string{"en": "High waves"}})
	res, err := fanout.Run(ctx, alertID)
	if err != nil || res.Sent != 1 || res.Invalid != 1 {
		t.Fatalf("want 1 sent + 1 invalid: %+v %v", res, err)
	}
	if n := l.count(t, `SELECT count(*) FROM devices WHERE push_token_enc IS NOT NULL`); n != 1 {
		t.Fatalf("dead token must be cleared, %d tokens remain", n)
	}
}
