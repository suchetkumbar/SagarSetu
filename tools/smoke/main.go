// Command smoke is the local acceptance test. It runs inside the cluster,
// checks every component and prints a pass/fail table. It retries each check
// until SMOKE_TIMEOUT (default 3m), so it can start while pods are still
// warming up, and exits non-zero if any check never passes.
//
// The checks go beyond "port open":
//   - each SagarSetu service's /readyz, which covers that service's own dependencies;
//   - PostGIS present in the application database;
//   - an S3 write/read/delete round trip through Garage, using the service credentials;
//   - tusd rejects an unsigned upload (proves the api hooks are wired);
//   - the end-to-end core loop: a signed report submitted 3 times is stored
//     exactly once, and its signed photo upload is recorded against it;
//   - NATS JetStream, Martin and Keycloak health endpoints.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"sagarsetu/pkg/client"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/report"
)

// martinPublishesOnlyIncidents is a privacy regression check. Martin must
// serve the aggregated incidents_map layer and nothing else: auto-publishing
// would expose report locations and device (home) locations as tiles.
func martinPublishesOnlyIncidents(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, env("MARTIN_URL", "http://martin:3000")+"/catalog", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var cat struct {
		Tiles map[string]any `json:"tiles"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cat); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	if _, ok := cat.Tiles["incidents_map"]; !ok || len(cat.Tiles) != 1 {
		names := make([]string, 0, len(cat.Tiles))
		for k := range cat.Tiles {
			names = append(names, k)
		}
		return fmt.Errorf("martin must publish exactly [incidents_map], publishes %v", names)
	}
	return nil
}

// tusRejectsUnsigned proves tusd consults the api hook: an upload without
// signed metadata must be refused at creation, before any byte is stored.
func tusRejectsUnsigned(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, env("TUSD_URL", "http://tusd:1080/files/"), nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", "12")
	req.Header.Set("Upload-Metadata", "filename c21va2UudHh0") // base64("smoke.txt")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusCreated {
		return errors.New("unsigned upload was accepted: tusd hooks are not wired")
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("hook endpoint unreachable? status %d", resp.StatusCode)
	}
	return nil
}

// coreLoop exercises the whole Phase 1 backend path in the cluster:
// sign → submit three times (simulating retries) → exactly one row in PostGIS
// → signed photo upload through tusd → media row recorded against the report.
func coreLoop(ctx context.Context) error {
	c, err := client.New(env("API_URL", "http://api:8080"), env("TUSD_URL", "http://tusd:1080/files/"))
	if err != nil {
		return err
	}
	mediaID := uuid.Must(uuid.NewV7()).String()
	r := c.NewReport("abnormal_waves", 3, 13.0827, 80.2707, report.Media{ID: mediaID, Kind: "photo"})
	r.AppVersion = "smoke"
	signed, err := c.Sign(r)
	if err != nil {
		return err
	}
	for i := 0; i < 3; i++ {
		resp, err := c.Submit(ctx, signed)
		if err != nil {
			return fmt.Errorf("submit %d: %w", i+1, err)
		}
		if resp.Status != http.StatusAccepted {
			return fmt.Errorf("submit %d: status %d: %s", i+1, resp.Status, resp.Body)
		}
	}
	if _, err := c.Upload(ctx, r.ID, mediaID, "photo", bytes.Repeat([]byte{0xFF, 0xD8}, 512)); err != nil {
		return fmt.Errorf("upload: %w", err)
	}

	pool, err := deps.OpenPostgres(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	for {
		var reports, media, clustered int
		err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM reports WHERE id = $1),
		                                  (SELECT count(*) FROM media WHERE id = $2 AND report_id = $1),
		                                  (SELECT count(*) FROM reports WHERE id = $1 AND incident_id IS NOT NULL)`,
			r.ID, mediaID).Scan(&reports, &media, &clustered)
		switch {
		case err != nil:
			return fmt.Errorf("query: %w", err)
		case reports > 1:
			return fmt.Errorf("idempotency broken: %d rows for one report", reports)
		case reports == 1 && media == 1 && clustered == 1:
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not persisted in time (reports=%d media=%d clustered=%d)", reports, media, clustered)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

type check struct {
	name string
	fn   func(ctx context.Context) error
}

type result struct {
	name     string
	err      error
	attempts int
	took     time.Duration
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	timeout, err := time.ParseDuration(env("SMOKE_TIMEOUT", "3m"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad SMOKE_TIMEOUT:", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	checks := []check{}
	for _, svc := range []string{"api", "ingest-worker", "media-worker", "cluster-worker", "alerts", "moderation-web"} {
		url := fmt.Sprintf("http://%s:8080/readyz", svc)
		checks = append(checks, check{"service/" + svc, func(ctx context.Context) error { return deps.HTTPGetOK(ctx, url) }})
	}
	checks = append(checks,
		check{"postgres+postgis", postgres},
		check{"nats-jetstream", httpOK(env("NATS_HEALTH_URL", "http://nats-headless:8222/healthz?js-enabled-only=true"))},
		check{"garage/admin-health", httpOK(env("GARAGE_HEALTH_URL", "http://garage:3903/health"))},
		check{"garage/s3-roundtrip", s3RoundTrip},
		check{"tusd/rejects-unsigned", tusRejectsUnsigned},
		check{"core-loop/report+media+incident", coreLoop},
		check{"martin", httpOK(env("MARTIN_HEALTH_URL", "http://martin:3000/health"))},
		check{"martin/publishes-only-incidents", martinPublishesOnlyIncidents},
		check{"keycloak", httpOK(env("KEYCLOAK_HEALTH_URL", "http://keycloak:9000/health/ready"))},
		check{"keycloak/realm", httpOK(env("OIDC_DISCOVERY_URL", "http://keycloak:8080/realms/sagarsetu/.well-known/openid-configuration"))},
	)

	results := make([]result, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = retry(ctx, c)
		}()
	}
	wg.Wait()

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "CHECK\tRESULT\tATTEMPTS\tTIME\tDETAIL")
	failed := 0
	for _, r := range results {
		status, detail := "PASS", ""
		if r.err != nil {
			status, detail = "FAIL", r.err.Error()
			failed++
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", r.name, status, r.attempts, r.took.Round(time.Millisecond), detail)
	}
	_ = tw.Flush()
	if failed > 0 {
		fmt.Printf("\n%d of %d checks FAILED\n", failed, len(results))
		os.Exit(1)
	}
	fmt.Printf("\nall %d checks passed\n", len(results))
}

func retry(ctx context.Context, c check) result {
	start := time.Now()
	r := result{name: c.name}
	for {
		r.attempts++
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r.err = c.fn(actx)
		cancel()
		if r.err == nil || ctx.Err() != nil {
			r.took = time.Since(start)
			return r
		}
		select {
		case <-ctx.Done():
			r.took = time.Since(start)
			return r
		case <-time.After(2 * time.Second):
		}
	}
}

func httpOK(url string) func(context.Context) error {
	return func(ctx context.Context) error { return deps.HTTPGetOK(ctx, url) }
}

func postgres(ctx context.Context) error {
	pool, err := deps.OpenPostgres(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return deps.PostgresCheck(pool).Fn(ctx)
}

func s3RoundTrip(ctx context.Context) error {
	cfg, err := deps.S3ConfigFromEnv()
	if err != nil {
		return err
	}
	c := deps.OpenS3(cfg)
	key := fmt.Sprintf("smoke/%d.txt", time.Now().UnixNano())
	payload := []byte("sagarsetu smoke")
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(key), Body: bytes.NewReader(payload)}); err != nil {
		return fmt.Errorf("put: %w", err)
	}
	defer func() {
		_, _ = c.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(key)})
	}()
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	defer func() { _ = out.Body.Close() }()
	got, _ := io.ReadAll(out.Body)
	if !bytes.Equal(got, payload) {
		return errors.New("read-back mismatch")
	}
	return nil
}
