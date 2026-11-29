// Package deps opens connections to SagarSetu's backing services and provides
// matching readiness checks. Every connector is configured from environment
// variables so the same binary runs locally, in CI and in the cluster.
//
// Connections are opened lazily or with retry so a pod can start before its
// dependencies are up; readiness (not a crash loop) reports the gap.
package deps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/health"
)

// ErrMissingEnv is returned when a required variable is unset.
var ErrMissingEnv = errors.New("missing required environment variable")

func mustEnv(key string) (string, error) {
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("%w: %s", ErrMissingEnv, key)
	}
	return v, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ---------- PostgreSQL / PostGIS ----------

// OpenPostgres creates a pool from DATABASE_URL. pgxpool connects lazily, so
// this succeeds even when the database is down.
func OpenPostgres(ctx context.Context) (*pgxpool.Pool, error) {
	url, err := mustEnv("DATABASE_URL")
	if err != nil {
		return nil, err
	}
	return OpenPostgresURL(ctx, url)
}

// OpenPostgresURL is OpenPostgres with an explicit URL.
func OpenPostgresURL(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	// Small pools: the whole platform shares one modest Postgres instance.
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = 5 * time.Minute
	return pgxpool.NewWithConfig(ctx, cfg)
}

// PostgresCheck verifies connectivity and that the PostGIS extension is
// installed, since every spatial feature depends on it.
func PostgresCheck(pool *pgxpool.Pool) health.Check {
	return health.Check{Name: "postgres", Critical: true, Fn: func(ctx context.Context) error {
		var v string
		if err := pool.QueryRow(ctx, "SELECT postgis_lib_version()").Scan(&v); err != nil {
			return fmt.Errorf("postgis query: %w", err)
		}
		return nil
	}}
}

// ---------- NATS JetStream ----------

// OpenNATS connects to NATS_URL and keeps retrying forever in the background,
// so a NATS restart degrades readiness instead of killing the process.
func OpenNATS(name string) (*nats.Conn, error) {
	return OpenNATSURL(envOr("NATS_URL", nats.DefaultURL), name)
}

// OpenNATSURL is OpenNATS with an explicit URL.
func OpenNATSURL(url, name string) (*nats.Conn, error) {
	return nats.Connect(url,
		nats.Name(name),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(time.Second),
		nats.ReconnectJitter(500*time.Millisecond, 2*time.Second),
	)
}

// NATSCheck verifies the connection is up and JetStream answers. A plain NATS
// connection is not enough: all report traffic depends on JetStream storage.
func NATSCheck(nc *nats.Conn) health.Check {
	return health.Check{Name: "nats-jetstream", Critical: true, Fn: func(ctx context.Context) error {
		if !nc.IsConnected() {
			return fmt.Errorf("nats not connected (status %s)", nc.Status())
		}
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		if _, err := js.AccountInfo(ctx); err != nil {
			return fmt.Errorf("jetstream account info: %w", err)
		}
		return nil
	}}
}

// ---------- S3-compatible object storage (Garage) ----------

// S3Config is read from the standard AWS variables plus S3_ENDPOINT/S3_BUCKET.
type S3Config struct {
	Endpoint, Region, AccessKeyID, SecretAccessKey, Bucket string
}

// S3ConfigFromEnv reads S3Config from the environment.
func S3ConfigFromEnv() (S3Config, error) {
	var c S3Config
	var err error
	if c.Endpoint, err = mustEnv("S3_ENDPOINT"); err != nil {
		return c, err
	}
	if c.AccessKeyID, err = mustEnv("AWS_ACCESS_KEY_ID"); err != nil {
		return c, err
	}
	if c.SecretAccessKey, err = mustEnv("AWS_SECRET_ACCESS_KEY"); err != nil {
		return c, err
	}
	if c.Bucket, err = mustEnv("S3_BUCKET"); err != nil {
		return c, err
	}
	c.Region = envOr("AWS_REGION", "garage")
	return c, nil
}

// OpenS3 builds a path-style S3 client (Garage does not need DNS-style buckets).
func OpenS3(c S3Config) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(c.Endpoint),
		Region:       c.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, ""),
		UsePathStyle: true,
	})
}

// S3Check verifies the credentials can reach the bucket.
func S3Check(client *s3.Client, bucket string) health.Check {
	return health.Check{Name: "object-storage", Critical: true, Fn: func(ctx context.Context) error {
		_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
		if err != nil {
			return fmt.Errorf("head bucket %s: %w", bucket, err)
		}
		return nil
	}}
}

// ---------- Plain HTTP dependencies (Keycloak, Martin, ...) ----------

var httpClient = &http.Client{Timeout: 5 * time.Second}

// HTTPCheck passes when GET url returns a 2xx status.
func HTTPCheck(name, url string, critical bool) health.Check {
	return health.Check{Name: name, Critical: critical, Fn: func(ctx context.Context) error {
		return HTTPGetOK(ctx, url)
	}}
}

// HTTPGetOK performs a GET and requires a 2xx status.
func HTTPGetOK(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return nil
}
