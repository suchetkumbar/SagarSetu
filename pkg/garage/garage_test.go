package garage

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeGarage is an in-memory imitation of the admin API endpoints we use.
type fakeGarage struct {
	mu        sync.Mutex
	hasRole   bool
	version   int64
	buckets   map[string]string // alias -> id
	keys      map[string]bool
	grants    map[string]bool // bucketID/keyID
	calls     map[string]int
	failFirst int // number of requests that fail with 503 (simulates startup)
}

func newFake() *fakeGarage {
	return &fakeGarage{buckets: map[string]string{}, keys: map[string]bool{}, grants: map[string]bool{}, calls: map[string]int{}}
}

func (f *fakeGarage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.failFirst > 0 {
		f.failFirst--
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	op := r.URL.Path[len("/v2/"):]
	f.calls[op]++
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	enc := json.NewEncoder(w)
	switch op {
	case "GetClusterStatus":
		role := any(nil)
		if f.hasRole {
			role = map[string]any{"zone": "dc1"}
		}
		_ = enc.Encode(map[string]any{"layoutVersion": f.version, "nodes": []any{map[string]any{"id": "n1", "isUp": true, "role": role}}})
	case "UpdateClusterLayout":
		_ = enc.Encode(map[string]any{})
	case "GetClusterLayout":
		_ = enc.Encode(map[string]any{"version": f.version})
	case "ApplyClusterLayout":
		if int64(body["version"].(float64)) != f.version+1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.version++
		f.hasRole = true
		_ = enc.Encode(map[string]any{})
	case "GetBucketInfo":
		id, ok := f.buckets[r.URL.Query().Get("globalAlias")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = enc.Encode(map[string]any{"id": id})
	case "CreateBucket":
		alias := body["globalAlias"].(string)
		f.buckets[alias] = "id-" + alias
		_ = enc.Encode(map[string]any{"id": f.buckets[alias]})
	case "GetKeyInfo":
		if !f.keys[r.URL.Query().Get("id")] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = enc.Encode(map[string]any{})
	case "ImportKey":
		f.keys[body["accessKeyId"].(string)] = true
		_ = enc.Encode(map[string]any{})
	case "AllowBucketKey":
		f.grants[body["bucketId"].(string)+"/"+body["accessKeyId"].(string)] = true
		_ = enc.Encode(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

var plan = Plan{Zone: "dc1", CapacityBytes: 1 << 30, Buckets: []string{"media", "media-incoming"}, KeyName: "svc", AccessKeyID: "GKabc", SecretAccessKey: "s"}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestBootstrapConvergesAndIsIdempotent(t *testing.T) {
	f := newFake()
	f.failFirst = 2 // admin API not ready for the first two requests
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "tok"}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for run := 0; run < 2; run++ {
		if err := Bootstrap(ctx, c, plan, quiet()); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}

	if f.version != 1 || f.calls["ApplyClusterLayout"] != 1 {
		t.Errorf("layout should be applied exactly once: version=%d applies=%d", f.version, f.calls["ApplyClusterLayout"])
	}
	if f.calls["CreateBucket"] != 2 || f.calls["ImportKey"] != 1 {
		t.Errorf("buckets/keys must be created once: %v", f.calls)
	}
	for _, b := range plan.Buckets {
		if !f.grants["id-"+b+"/GKabc"] {
			t.Errorf("missing grant on %s", b)
		}
	}
}

func TestBootstrapGivesUpWhenContextExpires(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1", Token: "tok", HTTP: &http.Client{Timeout: 100 * time.Millisecond}}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := Bootstrap(ctx, c, plan, quiet()); err == nil {
		t.Fatal("expected error against unreachable admin API")
	}
}
