// Command smoke is the Phase 0 acceptance test. It runs inside the cluster,
// checks every component and prints a pass/fail table. It retries each check
// until SMOKE_TIMEOUT (default 3m), so it can start while pods are still
// warming up, and exits non-zero if any check never passes.
//
// The checks go beyond "port open":
//   - each SagarSetu service's /readyz, which covers that service's own dependencies;
//   - PostGIS present in the application database;
//   - an S3 write/read/delete round trip through Garage, using the service credentials;
//   - a complete two-request tus upload through tusd into Garage;
//   - NATS JetStream, Martin and Keycloak health endpoints.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"sagarsetu/pkg/deps"
)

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
		check{"tusd/upload", tusUpload},
		check{"martin", httpOK(env("MARTIN_HEALTH_URL", "http://martin:3000/health"))},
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

// tusUpload performs a complete tus 1.0 upload: a creation POST and then one
// PATCH carrying all the bytes. It proves that tusd can write to Garage, not
// just that it listens.
func tusUpload(ctx context.Context) error {
	base := env("TUSD_URL", "http://tusd:1080/files/")
	data := []byte("smoke-upload")

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base, nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", fmt.Sprint(len(data)))
	req.Header.Set("Upload-Metadata", "filename c21va2UudHh0") // base64("smoke.txt")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("create: status %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return errors.New("create: no Location header")
	}
	if strings.HasPrefix(loc, "/") { // relative location
		loc = strings.TrimSuffix(base, "/files/") + loc
	}

	req, _ = http.NewRequestWithContext(ctx, http.MethodPatch, loc, bytes.NewReader(data))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("patch: status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Upload-Offset"); got != fmt.Sprint(len(data)) {
		return fmt.Errorf("patch: offset %q, want %d", got, len(data))
	}
	return nil
}
