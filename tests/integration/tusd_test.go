//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"sagarsetu/pkg/client"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/garage"
	"sagarsetu/pkg/intake"
	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

// recorder captures published messages, deduplicating by Nats-Msg-Id like JetStream.
type recorder struct {
	mu   sync.Mutex
	seen map[string]bool
	msgs []*nats.Msg
}

func (r *recorder) PublishMsg(_ context.Context, m *nats.Msg, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := m.Header.Get(jetstream.MsgIDHeader)
	if r.seen[id] {
		return &jetstream.PubAck{Duplicate: true}, nil
	}
	r.seen[id] = true
	r.msgs = append(r.msgs, m)
	return &jetstream.PubAck{}, nil
}

func (r *recorder) all() []*nats.Msg {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*nats.Msg(nil), r.msgs...)
}

// TestTusdUploadsAreAuthorisedByAPIHooks runs the real tusd image against real
// Garage, calling our hook handler on the host. It proves the hook wire
// format matches what tusd 2.10 sends, and that unsigned uploads store nothing.
func TestTusdUploadsAreAuthorisedByAPIHooks(t *testing.T) {
	ctx := context.Background()

	// 1. Hook server on the host (tusd reaches it through Testcontainers' host access).
	rec := &recorder{seen: map[string]bool{}}
	srv := intake.New(rec, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hookPort := ln.Addr().(*net.TCPAddr).Port
	hs := &http.Server{Handler: srv.TusdHooks(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })

	// 2. Garage + tusd on a private network.
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(ctx) })

	adminToken := randHex(t, 24)
	g := start(t, testcontainers.ContainerRequest{
		Image:          garageImage,
		ExposedPorts:   []string{"3900/tcp", "3903/tcp"},
		Networks:       []string{nw.Name},
		NetworkAliases: map[string][]string{nw.Name: {"garage"}},
		Env:            map[string]string{"GARAGE_RPC_SECRET": randHex(t, 32), "GARAGE_ADMIN_TOKEN": adminToken},
		Files:          []testcontainers.ContainerFile{{Reader: strings.NewReader(garageToml), ContainerFilePath: "/etc/garage.toml", FileMode: 0o644}},
		WaitingFor:     wait.ForListeningPort("3903/tcp"),
	})
	keyID, secret := "GK"+randHex(t, 12), randHex(t, 32)
	bctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err = garage.Bootstrap(bctx, &garage.Client{BaseURL: "http://" + endpoint(t, g, "3903/tcp"), Token: adminToken},
		garage.Plan{Zone: "dc1", CapacityBytes: 1e9, Buckets: []string{"media-incoming"}, KeyName: "t", AccessKeyID: keyID, SecretAccessKey: secret},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s3c := deps.OpenS3(deps.S3Config{Endpoint: "http://" + endpoint(t, g, "3900/tcp"), Region: "garage", AccessKeyID: keyID, SecretAccessKey: secret})
	eventually(t, time.Minute, "garage bucket ready", func() (bool, error) {
		_, err := s3c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("media-incoming")})
		return err == nil, err
	})

	tus := start(t, testcontainers.ContainerRequest{
		Image:           tusdImage,
		ExposedPorts:    []string{"1080/tcp"},
		Networks:        []string{nw.Name},
		HostAccessPorts: []int{hookPort},
		Env:             map[string]string{"AWS_ACCESS_KEY_ID": keyID, "AWS_SECRET_ACCESS_KEY": secret, "AWS_REGION": "garage"},
		Cmd: []string{
			"-host=0.0.0.0", "-port=1080", "-base-path=/files/",
			"-s3-bucket=media-incoming", "-s3-endpoint=http://garage:3900",
			"-hooks-http=" + fmt.Sprintf("http://%s:%d/internal/tusd/hooks", testcontainers.HostInternal, hookPort),
			"-hooks-enabled-events=pre-create,pre-finish,post-finish",
			"-disable-download",
		},
		WaitingFor: wait.ForListeningPort("1080/tcp"),
	})
	tusURL := "http://" + endpoint(t, tus, "1080/tcp") + "/files/"

	c, err := client.New("", tusURL)
	if err != nil {
		t.Fatal(err)
	}
	reportID, mediaID := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
	photo := bytes.Repeat([]byte{0xFF, 0xD8, 0xFF}, 2000)

	// 3. A signed upload succeeds, lands in Garage, and yields one media event.
	if _, err := c.Upload(ctx, reportID, mediaID, "photo", photo); err != nil {
		t.Fatalf("signed upload failed: %v", err)
	}
	eventually(t, 10*time.Second, "media event", func() (bool, error) { return len(rec.all()) == 1, nil })
	time.Sleep(time.Second) // post-finish arrives after pre-finish; it must dedup
	msgs := rec.all()
	if len(msgs) != 1 || msgs[0].Subject != streams.SubjectMediaUploaded {
		t.Fatalf("want exactly one media.uploaded event, got %d", len(msgs))
	}
	var ev streams.MediaUploaded
	if err := json.Unmarshal(msgs[0].Data, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.MediaID != mediaID || ev.ReportID != reportID || ev.Size != int64(len(photo)) || ev.Bucket != "media-incoming" || ev.Key == "" {
		t.Fatalf("event fields wrong (tusd hook format mismatch?): %+v", ev)
	}
	obj, err := s3c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(ev.Bucket), Key: aws.String(ev.Key)})
	if err != nil || aws.ToInt64(obj.ContentLength) != int64(len(photo)) {
		t.Fatalf("object not in Garage at event key %q: %v", ev.Key, err)
	}

	// 4. An upload signed by a different device is rejected before any byte is stored.
	other, _ := client.New("", tusURL)
	_, err = forgedUpload(ctx, other, c.Signer.PublicKey(), reportID, uuid.Must(uuid.NewV7()).String(), photo)
	if !errors.Is(err, client.ErrUploadRejected) || !strings.Contains(err.Error(), "401") {
		t.Fatalf("forged upload must be rejected with 401, got %v", err)
	}

	// 5. Oversized uploads are rejected at creation.
	big := make([]byte, intake.MaxMediaBytes["photo"]+1)
	if _, err := c.Upload(ctx, reportID, uuid.Must(uuid.NewV7()).String(), "photo", big); !errors.Is(err, client.ErrUploadRejected) {
		t.Fatalf("oversized photo must be rejected, got %v", err)
	}
	if n := len(rec.all()); n != 1 {
		t.Fatalf("rejected uploads must not produce events, got %d", n)
	}
}

// forgedUpload signs with c's key but advertises someone else's public key,
// i.e. an attempt to upload on another device's behalf.
func forgedUpload(ctx context.Context, c *client.Client, advertisedKey, reportID, mediaID string, data []byte) (string, error) {
	size := int64(len(data))
	sig, _ := c.Signer.Sign(report.MediaSigningString(mediaID, reportID, "photo", size))
	md := map[string]string{
		intake.MetaReportID: reportID, intake.MetaMediaID: mediaID, intake.MetaKind: "photo",
		intake.MetaDeviceKey: advertisedKey, intake.MetaSignature: sig,
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.TusURL, nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", fmt.Sprint(size))
	req.Header.Set("Upload-Metadata", client.EncodeMetadata(md))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("%w: status %d", client.ErrUploadRejected, resp.StatusCode)
	}
	return resp.Header.Get("Location"), nil
}
