// Package garage is a minimal client for the Garage admin API v2, used to
// bootstrap a fresh object-storage node: assign the cluster layout, create
// buckets, register an access key and grant it bucket permissions.
//
// Every step is idempotent so the bootstrap Job can rerun safely on each
// deploy. API reference: https://garagehq.deuxfleurs.fr/api/garage-admin-v2.json
package garage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Client talks to the admin endpoint (default port 3903).
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// StatusError is a non-2xx admin API response.
type StatusError struct {
	Op   string
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("garage %s: HTTP %d: %s", e.Op, e.Code, e.Body)
}

// IsNotFound reports whether err is an admin API 404.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, op string, query url.Values, in, out any) error {
	u := c.BaseURL + "/v2/" + op
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("garage %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &StatusError{Op: op, Code: resp.StatusCode, Body: string(raw)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("garage %s: decode: %w", op, err)
		}
	}
	return nil
}

// Node is one entry of GetClusterStatus.nodes.
type Node struct {
	ID   string          `json:"id"`
	IsUp bool            `json:"isUp"`
	Role json.RawMessage `json:"role"`
}

// HasRole reports whether the node is already part of the layout.
func (n Node) HasRole() bool {
	return len(n.Role) > 0 && string(n.Role) != "null"
}

// ClusterStatus is the subset of GetClusterStatus we use.
type ClusterStatus struct {
	LayoutVersion int64  `json:"layoutVersion"`
	Nodes         []Node `json:"nodes"`
}

// ClusterStatus calls GET /v2/GetClusterStatus.
func (c *Client) ClusterStatus(ctx context.Context) (ClusterStatus, error) {
	var s ClusterStatus
	err := c.do(ctx, http.MethodGet, "GetClusterStatus", nil, nil, &s)
	return s, err
}

type roleChange struct {
	ID       string   `json:"id"`
	Zone     string   `json:"zone"`
	Capacity int64    `json:"capacity"`
	Tags     []string `json:"tags"`
}

type layout struct {
	Version int64 `json:"version"`
}

// EnsureLayout assigns every node without a role to zone with capacity bytes
// and applies the new layout version. No-op when all nodes have roles.
func (c *Client) EnsureLayout(ctx context.Context, zone string, capacity int64) (bool, error) {
	st, err := c.ClusterStatus(ctx)
	if err != nil {
		return false, err
	}
	var roles []roleChange
	for _, n := range st.Nodes {
		if !n.HasRole() {
			roles = append(roles, roleChange{ID: n.ID, Zone: zone, Capacity: capacity, Tags: []string{}})
		}
	}
	if len(roles) == 0 {
		return false, nil
	}
	if err := c.do(ctx, http.MethodPost, "UpdateClusterLayout", nil, map[string]any{"roles": roles}, nil); err != nil {
		return false, err
	}
	var cur layout
	if err := c.do(ctx, http.MethodGet, "GetClusterLayout", nil, nil, &cur); err != nil {
		return false, err
	}
	if err := c.do(ctx, http.MethodPost, "ApplyClusterLayout", nil, map[string]int64{"version": cur.Version + 1}, nil); err != nil {
		return false, err
	}
	return true, nil
}

type bucketInfo struct {
	ID string `json:"id"`
}

// EnsureBucket returns the bucket ID for alias, creating the bucket if needed.
func (c *Client) EnsureBucket(ctx context.Context, alias string) (id string, created bool, err error) {
	var b bucketInfo
	err = c.do(ctx, http.MethodGet, "GetBucketInfo", url.Values{"globalAlias": {alias}}, nil, &b)
	if err == nil {
		return b.ID, false, nil
	}
	if !IsNotFound(err) {
		return "", false, err
	}
	if err := c.do(ctx, http.MethodPost, "CreateBucket", nil, map[string]string{"globalAlias": alias}, &b); err != nil {
		return "", false, err
	}
	return b.ID, true, nil
}

// EnsureKey imports a key with a fixed ID and secret if it does not exist.
// Fixed keys keep local dev reproducible. In the cloud, keys come from
// SOPS-encrypted secrets and are imported the same way.
func (c *Client) EnsureKey(ctx context.Context, name, accessKeyID, secret string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "GetKeyInfo", url.Values{"id": {accessKeyID}}, nil, nil)
	if err == nil {
		return false, nil
	}
	if !IsNotFound(err) {
		return false, err
	}
	body := map[string]string{"accessKeyId": accessKeyID, "secretAccessKey": secret, "name": name}
	if err := c.do(ctx, http.MethodPost, "ImportKey", nil, body, nil); err != nil {
		return false, err
	}
	return true, nil
}

// Allow grants read and write on bucketID to accessKeyID. Owner is
// deliberately not granted: services must not delete or reconfigure buckets.
func (c *Client) Allow(ctx context.Context, bucketID, accessKeyID string) error {
	body := map[string]any{
		"bucketId":    bucketID,
		"accessKeyId": accessKeyID,
		"permissions": map[string]bool{"read": true, "write": true, "owner": false},
	}
	return c.do(ctx, http.MethodPost, "AllowBucketKey", nil, body, nil)
}

// Plan describes the desired state.
type Plan struct {
	Zone            string
	CapacityBytes   int64
	Buckets         []string
	KeyName         string
	AccessKeyID     string
	SecretAccessKey string
}

// Bootstrap converges Garage to the plan, retrying until ctx expires because
// the admin API may not be up yet when the Job starts.
func Bootstrap(ctx context.Context, c *Client, p Plan, log *slog.Logger) error {
	backoff := time.Second
	for {
		err := bootstrapOnce(ctx, c, p, log)
		if err == nil {
			return nil
		}
		log.Warn("bootstrap attempt failed, retrying", slog.Any("err", err), slog.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return fmt.Errorf("bootstrap: %w (last error: %w)", ctx.Err(), err)
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func bootstrapOnce(ctx context.Context, c *Client, p Plan, log *slog.Logger) error {
	changed, err := c.EnsureLayout(ctx, p.Zone, p.CapacityBytes)
	if err != nil {
		return err
	}
	log.Info("layout", slog.Bool("applied", changed))

	created, err := c.EnsureKey(ctx, p.KeyName, p.AccessKeyID, p.SecretAccessKey)
	if err != nil {
		return err
	}
	log.Info("access key", slog.String("key_name", p.KeyName), slog.Bool("created", created))

	for _, alias := range p.Buckets {
		id, created, err := c.EnsureBucket(ctx, alias)
		if err != nil {
			return err
		}
		if err := c.Allow(ctx, id, p.AccessKeyID); err != nil {
			return err
		}
		log.Info("bucket", slog.String("bucket", alias), slog.Bool("created", created))
	}
	return nil
}
