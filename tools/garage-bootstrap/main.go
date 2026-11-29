// Command garage-bootstrap converges a Garage node to the desired layout,
// buckets and access key. It runs as a Kubernetes Job after Garage starts and
// is safe to rerun.
//
// Environment:
//
//	GARAGE_ADMIN_URL       e.g. http://garage:3903
//	GARAGE_ADMIN_TOKEN     admin bearer token
//	GARAGE_BUCKETS         comma-separated bucket aliases
//	GARAGE_ZONE            layout zone (default dc1)
//	GARAGE_CAPACITY        node capacity, e.g. 2G (default 1G)
//	GARAGE_KEY_NAME        human-readable key name
//	AWS_ACCESS_KEY_ID      access key to import (GK + 24 hex chars)
//	AWS_SECRET_ACCESS_KEY  its secret (64 hex chars)
//	BOOTSTRAP_TIMEOUT      give up after this long (default 5m)
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"sagarsetu/pkg/garage"
	"sagarsetu/pkg/logging"
)

func main() {
	log := logging.New("garage-bootstrap")
	if err := run(); err != nil {
		log.Error("bootstrap failed", "err", err)
		os.Exit(1)
	}
	log.Info("bootstrap complete")
}

func run() error {
	log := logging.New("garage-bootstrap")
	capacity, err := parseSize(envOr("GARAGE_CAPACITY", "1G"))
	if err != nil {
		return err
	}
	timeout, err := time.ParseDuration(envOr("BOOTSTRAP_TIMEOUT", "5m"))
	if err != nil {
		return err
	}
	plan := garage.Plan{
		Zone:            envOr("GARAGE_ZONE", "dc1"),
		CapacityBytes:   capacity,
		Buckets:         splitList(os.Getenv("GARAGE_BUCKETS")),
		KeyName:         envOr("GARAGE_KEY_NAME", "sagarsetu-services"),
		AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
	}
	client := &garage.Client{BaseURL: strings.TrimRight(os.Getenv("GARAGE_ADMIN_URL"), "/"), Token: os.Getenv("GARAGE_ADMIN_TOKEN")}
	if client.BaseURL == "" || client.Token == "" || plan.AccessKeyID == "" || plan.SecretAccessKey == "" || len(plan.Buckets) == 0 {
		return fmt.Errorf("GARAGE_ADMIN_URL, GARAGE_ADMIN_TOKEN, GARAGE_BUCKETS, AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return garage.Bootstrap(ctx, client, plan, log)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseSize accepts plain bytes or a K/M/G/T suffix (powers of 1000, matching
// the garage CLI).
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for suffix, m := range map[string]int64{"K": 1e3, "M": 1e6, "G": 1e9, "T": 1e12} {
		if strings.HasSuffix(s, suffix) {
			mult, s = m, strings.TrimSuffix(s, suffix)
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}
