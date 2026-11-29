//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/client"
	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/ingest"
	"sagarsetu/pkg/intake"
	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

type loop struct {
	pool *pgxpool.Pool
	nc   *nats.Conn
	js   jetstream.JetStream
	api  *httptest.Server
}

// startLoop wires the real API handler, JetStream, PostGIS, and the ingest
// and media-record consumers, as in the cluster but in-process.
func startLoop(t *testing.T) *loop {
	t.Helper()
	pool := startPostGIS(t)
	nc := startNATS(t)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := streams.Ensure(ctx, js); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	mux := http.NewServeMux()
	srv := intake.New(js, log, nil)
	mux.Handle("POST /v1/reports", srv.Reports())
	mux.Handle("POST /v1/devices/push", srv.PushRegistrations())
	api := httptest.NewServer(mux)

	metrics := consume.NewMetrics(prometheus.NewRegistry())
	var wg sync.WaitGroup
	for _, o := range []consume.Options{
		{Stream: streams.Reports, Consumer: ingest.ReportConsumer(), Handler: ingest.Reports(pool, js)},
		{Stream: streams.Media, Consumer: ingest.MediaConsumer(), Handler: ingest.Media(pool)},
		{Stream: streams.Devices, Consumer: ingest.PushConsumer(), Handler: ingest.PushRegistrations(pool, testBox)},
	} {
		o.Log, o.Metrics, o.NC = log, metrics, nc
		wg.Add(1)
		go func() { defer wg.Done(); consume.Run(ctx, js, o) }()
	}
	t.Cleanup(func() { cancel(); wg.Wait(); api.Close() })
	return &loop{pool: pool, nc: nc, js: js, api: api}
}

func (l *loop) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := l.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestSameReportRetried100TimesCreatesOneRecord is the Phase 1 idempotency
// acceptance test: 100 submissions of one signed report (10 phones'-worth of
// concurrent retries) all get acknowledged, and exactly one row exists.
func TestSameReportRetried100TimesCreatesOneRecord(t *testing.T) {
	l := startLoop(t)
	c, err := client.New(l.api.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := c.Sign(c.NewReport("abnormal_waves", 3, 13.0827, 80.2707))
	if err != nil {
		t.Fatal(err)
	}

	var accepted, fresh atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				resp, err := c.Submit(context.Background(), signed)
				if err != nil {
					t.Errorf("submit: %v", err)
					return
				}
				if resp.Status == http.StatusAccepted {
					accepted.Add(1)
					if !resp.Duplicate {
						fresh.Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()

	if accepted.Load() != 100 {
		t.Fatalf("every retry must be acknowledged: %d/100", accepted.Load())
	}
	if fresh.Load() != 1 {
		t.Fatalf("exactly one submission should be new, got %d", fresh.Load())
	}

	q := `SELECT count(*) FROM reports WHERE id = $1`
	eventually(t, 30*time.Second, "report persisted", func() (bool, error) { return l.count(t, q, signed.ID) == 1, nil })
	time.Sleep(2 * time.Second) // let any stragglers through
	if n := l.count(t, q, signed.ID); n != 1 {
		t.Fatalf("want exactly 1 row, got %d", n)
	}
	if n := l.count(t, `SELECT count(*) FROM devices`); n != 1 {
		t.Fatalf("want 1 device row, got %d", n)
	}

	// The stored row matches the signed report.
	var hazard string
	var sev int
	var lat, lon float64
	err = l.pool.QueryRow(context.Background(),
		`SELECT hazard_type, severity, ST_Y(location_precise::geometry), ST_X(location_precise::geometry) FROM reports WHERE id = $1`,
		signed.ID).Scan(&hazard, &sev, &lat, &lon)
	if err != nil {
		t.Fatal(err)
	}
	if hazard != "abnormal_waves" || sev != 3 || lat < 13.08 || lat > 13.09 || lon < 80.27 || lon > 80.28 {
		t.Fatalf("stored row differs: %s %d %f %f", hazard, sev, lat, lon)
	}
}

// TestRetryAfterDedupWindowStillOneRecord covers retries that arrive after
// JetStream's 10-minute dedup window, e.g. a phone that was offline for hours
// and never saw the first 202. The database primary key must hold the line.
func TestRetryAfterDedupWindowStillOneRecord(t *testing.T) {
	l := startLoop(t)
	c, _ := client.New(l.api.URL, "")
	signed, _ := c.Sign(c.NewReport("erosion", 2, 15.49, 73.82))
	if resp, err := c.Submit(context.Background(), signed); err != nil || resp.Status != 202 {
		t.Fatalf("submit: %v %+v", err, resp)
	}
	q := `SELECT count(*) FROM reports WHERE id = $1`
	eventually(t, 30*time.Second, "first copy persisted", func() (bool, error) { return l.count(t, q, signed.ID) == 1, nil })

	// Simulate post-window retries: same report, fresh msg IDs, so JetStream
	// can't dedup them.
	env, _ := json.Marshal(streams.ReportEnvelope{V: 1, ReceivedAt: time.Now().UTC(), Body: signed.Body, Signature: signed.Signature})
	for i := 0; i < 5; i++ {
		m := nats.NewMsg(streams.SubjectReportAccepted)
		m.Data = env
		m.Header.Set(jetstream.MsgIDHeader, uuid.NewString())
		if _, err := l.js.PublishMsg(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	cons, err := l.js.Consumer(context.Background(), streams.Reports, "ingest")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, "redeliveries processed", func() (bool, error) {
		info, err := cons.Info(context.Background())
		if err != nil {
			return false, err
		}
		return info.NumPending == 0 && info.NumAckPending == 0 && info.AckFloor.Stream >= 6, nil
	})
	if n := l.count(t, q, signed.ID); n != 1 {
		t.Fatalf("want 1 row after post-window retries, got %d", n)
	}
}

// TestTamperedReportNeverReachesDatabase proves the ingest-side re-verification:
// a forged envelope injected straight into the stream is dead-lettered.
func TestTamperedReportNeverReachesDatabase(t *testing.T) {
	l := startLoop(t)
	c, _ := client.New(l.api.URL, "")
	signed, _ := c.Sign(c.NewReport("other", 1, 20.0, 86.0))
	forged := []byte(string(signed.Body[:len(signed.Body)-1]) + `,"note":"forged"}`)
	env, _ := json.Marshal(streams.ReportEnvelope{V: 1, ReceivedAt: time.Now().UTC(), Body: forged, Signature: signed.Signature})
	m := nats.NewMsg(streams.SubjectReportAccepted)
	m.Data = env
	if _, err := l.js.PublishMsg(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	dead, _ := l.js.Stream(context.Background(), streams.Dead)
	eventually(t, 30*time.Second, "forged report dead-lettered", func() (bool, error) {
		info, err := dead.Info(context.Background())
		return err == nil && info.State.Msgs == 1, err
	})
	if n := l.count(t, `SELECT count(*) FROM reports`); n != 0 {
		t.Fatalf("forged report persisted: %d rows", n)
	}
}

// TestMediaBeforeReportWaitsThenLands covers the media/report race: a media
// event that arrives first is retried until its report is ingested.
func TestMediaBeforeReportWaitsThenLands(t *testing.T) {
	l := startLoop(t)
	c, _ := client.New(l.api.URL, "")
	mediaID := uuid.Must(uuid.NewV7()).String()
	r := c.NewReport("coastal_flooding", 4, 21.5, 87.0, report.Media{ID: mediaID, Kind: "photo"})
	signed, _ := c.Sign(r)
	devID, _ := report.DeviceID(c.Signer.PublicKey())

	ev, _ := json.Marshal(streams.MediaUploaded{V: 1, MediaID: mediaID, ReportID: r.ID, DeviceID: devID, Kind: "photo",
		Size: 1234, Bucket: "media-incoming", Key: "obj-1", UploadID: "obj-1", FinishedAt: time.Now().UTC()})
	m := nats.NewMsg(streams.SubjectMediaUploaded)
	m.Data = ev
	m.Header.Set(jetstream.MsgIDHeader, mediaID)
	if _, err := l.js.PublishMsg(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second) // media is now waiting on a missing report
	if n := l.count(t, `SELECT count(*) FROM media`); n != 0 {
		t.Fatal("media must not land before its report")
	}

	if resp, err := c.Submit(context.Background(), signed); err != nil || resp.Status != 202 {
		t.Fatalf("submit: %v %+v", err, resp)
	}
	eventually(t, 45*time.Second, "media recorded after report", func() (bool, error) {
		return l.count(t, `SELECT count(*) FROM media WHERE id = $1 AND report_id = $2`, mediaID, r.ID) == 1, nil
	})
}
