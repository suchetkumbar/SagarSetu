//go:build integration

package integration

import (
	"context"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/client"
	"sagarsetu/pkg/cluster"
	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

// startClustering adds `workers` concurrent cluster consumers (one durable,
// so JetStream spreads messages across them), as if KEDA had scaled
// cluster-worker out.
func (l *loop) startClustering(t *testing.T, workers int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := consume.NewMetrics(prometheus.NewRegistry())
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			consume.Run(ctx, l.js, consume.Options{
				Stream: streams.Incidents, Consumer: cluster.Consumer(), Batch: 4,
				Handler: cluster.Handler(l.pool, l.js, cluster.Defaults), Log: log, Metrics: metrics, NC: l.nc,
			})
		}()
	}
	t.Cleanup(func() { cancel(); wg.Wait() })
}

// offset moves a point by (north, east) metres.
func offset(lat, lon, northM, eastM float64) (float64, float64) {
	return lat + northM/111_320.0, lon + eastM/(111_320.0*math.Cos(lat*math.Pi/180))
}

func submit(t *testing.T, c *client.Client, r *report.Report) {
	t.Helper()
	s, err := c.Sign(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Submit(context.Background(), s)
	if err != nil || resp.Status != http.StatusAccepted {
		t.Fatalf("submit: %v %+v", err, resp)
	}
}

func (l *loop) waitClustered(t *testing.T, n int) {
	t.Helper()
	eventually(t, 60*time.Second, "reports clustered", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM reports WHERE incident_id IS NOT NULL`) == n, nil
	})
}

type incidentRow struct {
	hazard                string
	reports, devices, sev int
	score, radius, distM  float64
}

func (l *loop) incidents(t *testing.T, baseLat, baseLon float64) []incidentRow {
	t.Helper()
	rows, err := l.pool.Query(context.Background(), `
		SELECT hazard_type, report_count, device_count, max_severity, hotspot_score, radius_m,
		       ST_Distance(centroid, ST_SetSRID(ST_MakePoint($2, $1), 4326)::geography)
		  FROM incidents ORDER BY report_count DESC`, baseLat, baseLon)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []incidentRow
	for rows.Next() {
		var r incidentRow
		if err := rows.Scan(&r.hazard, &r.reports, &r.devices, &r.sev, &r.score, &r.radius, &r.distM); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// TestTwentyNearbyReportsBecomeOneIncident is the Phase 2 clustering
// acceptance test: 20 phones reporting the same hazard within ~500 m and 10
// minutes form exactly one incident, even with 4 cluster workers racing.
// Controls: a far-away report, a different hazard at the same spot, and the
// same hazard a day earlier each form their own incidents.
func TestTwentyNearbyReportsBecomeOneIncident(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 4)
	const lat, lon = 13.0827, 80.2707 // Marina Beach, Chennai

	rng := rand.New(rand.NewPCG(1, 2))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { // concurrent phones
			defer wg.Done()
			c, _ := client.New(l.api.URL, "")
			la, lo := offset(lat, lon, (rng.Float64()-0.5)*1000, (rng.Float64()-0.5)*1000)
			r := c.NewReport("abnormal_waves", 3, la, lo)
			r.ObservedAt = time.Now().UTC().Add(-time.Duration(rng.IntN(600)) * time.Second).Truncate(time.Second)
			submit(t, c, r)
		}()
	}
	wg.Wait()

	far, _ := client.New(l.api.URL, "")
	fla, flo := offset(lat, lon, 50_000, 0) // 50 km north
	submit(t, far, far.NewReport("abnormal_waves", 3, fla, flo))

	other, _ := client.New(l.api.URL, "")
	submit(t, other, other.NewReport("coastal_flooding", 2, lat, lon))

	earlier, _ := client.New(l.api.URL, "")
	old := earlier.NewReport("abnormal_waves", 3, lat, lon)
	old.ObservedAt = time.Now().UTC().Add(-26 * time.Hour).Truncate(time.Second)
	submit(t, earlier, old)

	l.waitClustered(t, 23)
	inc := l.incidents(t, lat, lon)
	if len(inc) != 4 {
		t.Fatalf("want 4 incidents (1 cluster + 3 controls), got %d: %+v", len(inc), inc)
	}
	main := inc[0]
	if main.reports != 20 || main.devices != 20 || main.hazard != "abnormal_waves" {
		t.Fatalf("main incident: %+v", main)
	}
	if main.distM > 300 {
		t.Fatalf("centroid %.0f m from the cluster centre", main.distM)
	}
	if main.radius > 900 {
		t.Fatalf("radius %.0f m: should be about 700 m or less", main.radius)
	}
	// 20 independent devices × (3/4) × 0.5 reputation × decay (≤10 min old) ≈ 7.3-7.5
	if main.score < 7.0 || main.score > 7.5 {
		t.Fatalf("hotspot score %.2f out of expected range", main.score)
	}
	for _, ctl := range inc[1:] {
		if ctl.reports != 1 {
			t.Fatalf("control incident should have 1 report: %+v", ctl)
		}
	}
	t.Logf("incident: %d reports, %d devices, score %.2f, radius %.0f m, centroid %.0f m from centre",
		main.reports, main.devices, main.score, main.radius, main.distM)
}

// TestOnePhoneCannotFakeACrowd: 20 reports from a single device form one
// incident whose score counts that device once.
func TestOnePhoneCannotFakeACrowd(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 2)
	c, _ := client.New(l.api.URL, "")
	for i := 0; i < 20; i++ {
		la, lo := offset(15.49, 73.82, float64(i*10), 0)
		submit(t, c, c.NewReport("erosion", 4, la, lo))
	}
	l.waitClustered(t, 20)
	inc := l.incidents(t, 15.49, 73.82)
	if len(inc) != 1 || inc[0].reports != 20 || inc[0].devices != 1 {
		t.Fatalf("want one incident with 20 reports from 1 device: %+v", inc)
	}
	if inc[0].score > 0.51 {
		t.Fatalf("one device's score must be at most sev/4 × 0.5 = 0.5, got %.2f", inc[0].score)
	}
}

// TestRetentionPurgesPreciseLocationButKeepsCoarse checks the privacy
// promise: old reports lose precise coordinates once their incident is no
// longer active, and keep a ~1 km point.
func TestRetentionPurgesPreciseLocationButKeepsCoarse(t *testing.T) {
	l := startLoop(t)
	l.startClustering(t, 1)
	c, _ := client.New(l.api.URL, "")
	submit(t, c, c.NewReport("unusual_sea", 2, 19.0760, 72.8777))
	l.waitClustered(t, 1)
	ctx := context.Background()
	if _, err := l.pool.Exec(ctx, `UPDATE reports SET received_at = now() - interval '40 days'`); err != nil {
		t.Fatal(err)
	}

	n, err := cluster.PurgePreciseLocations(ctx, l.pool, 30*24*time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("active incident: nothing may be purged (n=%d err=%v)", n, err)
	}
	if _, err := l.pool.Exec(ctx, `UPDATE incidents SET status = 'closed'`); err != nil {
		t.Fatal(err)
	}
	if n, err = cluster.PurgePreciseLocations(ctx, l.pool, 30*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("closed incident: want 1 purged, got %d (%v)", n, err)
	}
	var precise, coarse int
	var dist float64
	err = l.pool.QueryRow(ctx, `
		SELECT count(location_precise), count(location_coarse),
		       max(ST_Distance(location_coarse, ST_SetSRID(ST_MakePoint(72.8777, 19.0760), 4326)::geography))
		  FROM reports`).Scan(&precise, &coarse, &dist)
	if err != nil {
		t.Fatal(err)
	}
	if precise != 0 || coarse != 1 || dist > 1000 {
		t.Fatalf("want precise purged and coarse kept within 1 km: precise=%d coarse=%d dist=%.0f", precise, coarse, dist)
	}
}
