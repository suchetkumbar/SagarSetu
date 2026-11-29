package intake

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// fakeJS imitates JetStream publish with Nats-Msg-Id dedup.
type fakeJS struct {
	mu   sync.Mutex
	msgs []*nats.Msg
	seen map[string]bool
	err  error
}

func (f *fakeJS) PublishMsg(_ context.Context, m *nats.Msg, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	id := m.Header.Get(jetstream.MsgIDHeader)
	if f.seen[id] {
		return &jetstream.PubAck{Duplicate: true}, nil
	}
	f.seen[id] = true
	f.msgs = append(f.msgs, m)
	return &jetstream.PubAck{}, nil
}

func newServer(js Publisher) *Server {
	s := New(js, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	s.Now = func() time.Time { return now }
	return s
}

func signedReport(t *testing.T, s *report.Signer) ([]byte, string, *report.Report) {
	t.Helper()
	r := &report.Report{
		V: 1, ID: uuid.Must(uuid.NewV7()).String(), DeviceKey: s.PublicKey(),
		Hazard: "coastal_flooding", Severity: 4, Lat: 19.07, Lon: 72.87, AccuracyM: 8,
		ObservedAt: now.Add(-10 * time.Minute),
	}
	body, _ := json.Marshal(r)
	sig, err := s.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	return body, sig, r
}

func post(h http.Handler, body []byte, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/reports", bytes.NewReader(body))
	if sig != "" {
		req.Header.Set(report.SignatureHdr, sig)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAcceptsSignedReportAndPublishesEnvelope(t *testing.T) {
	js := &fakeJS{}
	signer, _ := report.NewSigner()
	body, sig, r := signedReport(t, signer)

	rec := post(newServer(js).Reports(), body, sig)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rec.Code, rec.Body)
	}
	if len(js.msgs) != 1 {
		t.Fatalf("want 1 published message, got %d", len(js.msgs))
	}
	m := js.msgs[0]
	if m.Subject != streams.SubjectReportAccepted || m.Header.Get(jetstream.MsgIDHeader) != r.ID {
		t.Fatalf("wrong subject or msg id: %s %s", m.Subject, m.Header.Get(jetstream.MsgIDHeader))
	}
	var env streams.ReportEnvelope
	if err := json.Unmarshal(m.Data, &env); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env.Body, body) {
		t.Fatal("envelope must carry the exact signed bytes")
	}
	if err := report.Verify(signer.PublicKey(), env.Body, env.Signature); err != nil {
		t.Fatalf("signature in envelope must still verify: %v", err)
	}
	if !env.ReceivedAt.Equal(now) {
		t.Fatalf("received_at must be server time, got %v", env.ReceivedAt)
	}
}

func TestRetriesAreAcknowledgedAsDuplicates(t *testing.T) {
	js := &fakeJS{}
	signer, _ := report.NewSigner()
	body, sig, _ := signedReport(t, signer)
	h := newServer(js).Reports()

	for i := 0; i < 5; i++ {
		rec := post(h, body, sig)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("retry %d: want 202, got %d", i, rec.Code)
		}
		var ab AcceptedBody
		_ = json.Unmarshal(rec.Body.Bytes(), &ab)
		if (i > 0) != ab.Duplicate {
			t.Fatalf("retry %d: duplicate=%v", i, ab.Duplicate)
		}
	}
	if len(js.msgs) != 1 {
		t.Fatalf("retries must not create new messages, got %d", len(js.msgs))
	}
}

func TestRejections(t *testing.T) {
	signer, _ := report.NewSigner()
	other, _ := report.NewSigner()
	body, sig, _ := signedReport(t, signer)
	otherSig, _ := other.Sign(body)

	invalid := strings.Replace(string(body), `"severity":4`, `"severity":9`, 1)
	invalidSig, _ := signer.Sign([]byte(invalid))

	cases := []struct {
		name string
		body []byte
		sig  string
		code int
	}{
		{"no signature", body, "", http.StatusUnauthorized},
		{"signed by another key", body, otherSig, http.StatusUnauthorized},
		{"tampered after signing", []byte(strings.Replace(string(body), "coastal_flooding", "erosion", 1)), sig, http.StatusUnauthorized},
		{"validly signed but invalid", []byte(invalid), invalidSig, http.StatusBadRequest},
		{"malformed json", []byte("{"), sig, http.StatusBadRequest},
		{"too large", bytes.Repeat([]byte(" "), report.MaxBodyBytes+10), sig, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			js := &fakeJS{}
			rec := post(newServer(js).Reports(), tc.body, tc.sig)
			if rec.Code != tc.code {
				t.Fatalf("want %d, got %d: %s", tc.code, rec.Code, rec.Body)
			}
			if len(js.msgs) != 0 {
				t.Fatal("rejected reports must never be published")
			}
		})
	}
}

func TestPublishFailureIsNotAcknowledged(t *testing.T) {
	js := &fakeJS{err: errors.New("jetstream unavailable")}
	signer, _ := report.NewSigner()
	body, sig, _ := signedReport(t, signer)
	rec := post(newServer(js).Reports(), body, sig)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("want 503 with Retry-After, got %d", rec.Code)
	}
}

// ---------- tusd hooks ----------

func hookBody(typ string, size int64, md map[string]string) []byte {
	b, _ := json.Marshal(map[string]any{
		"Type": typ,
		"Event": map[string]any{
			"Upload": map[string]any{
				"ID": "upload-1", "Size": size, "MetaData": md,
				"Storage": map[string]string{"Type": "s3store", "Bucket": "media-incoming", "Key": "upload-1"},
			},
			"HTTPRequest": map[string]any{"Method": "POST", "URI": "/files/"},
		},
	})
	return b
}

func mediaMeta(t *testing.T, s *report.Signer, reportID, mediaID, kind string, size int64) map[string]string {
	t.Helper()
	sig, err := s.Sign(report.MediaSigningString(mediaID, reportID, kind, size))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{MetaReportID: reportID, MetaMediaID: mediaID, MetaKind: kind, MetaDeviceKey: s.PublicKey(), MetaSignature: sig}
}

func callHook(h http.Handler, body []byte) (int, hookResponse) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/tusd/hooks", bytes.NewReader(body)))
	var hr hookResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &hr)
	return rec.Code, hr
}

func TestPreCreateAuthorisesOnlySignedBoundUploads(t *testing.T) {
	s, _ := report.NewSigner()
	rid, mid := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
	h := newServer(&fakeJS{}).TusdHooks()

	if _, hr := callHook(h, hookBody("pre-create", 1000, mediaMeta(t, s, rid, mid, "photo", 1000))); hr.RejectUpload {
		t.Fatal("valid upload rejected")
	}

	// Signature was for 1000 bytes; claiming 2000 must fail.
	if _, hr := callHook(h, hookBody("pre-create", 2000, mediaMeta(t, s, rid, mid, "photo", 1000))); !hr.RejectUpload || hr.HTTPResponse.StatusCode != 401 {
		t.Fatalf("size not bound by signature: %+v", hr)
	}
	big := MaxMediaBytes["photo"] + 1
	if _, hr := callHook(h, hookBody("pre-create", big, mediaMeta(t, s, rid, mid, "photo", big))); !hr.RejectUpload || hr.HTTPResponse.StatusCode != 413 {
		t.Fatalf("oversized photo not rejected: %+v", hr)
	}
	md := mediaMeta(t, s, rid, mid, "photo", 1000)
	md[MetaReportID] = "nope"
	if _, hr := callHook(h, hookBody("pre-create", 1000, md)); !hr.RejectUpload {
		t.Fatal("bad report id not rejected")
	}
	md = mediaMeta(t, s, rid, mid, "photo", 1000)
	md[MetaSignature] = base64.StdEncoding.EncodeToString([]byte("forged"))
	if _, hr := callHook(h, hookBody("pre-create", 1000, md)); !hr.RejectUpload {
		t.Fatal("forged signature not rejected")
	}
}

func TestFinishHooksPublishOneMediaEvent(t *testing.T) {
	js := &fakeJS{}
	s, _ := report.NewSigner()
	rid, mid := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
	h := newServer(js).TusdHooks()
	md := mediaMeta(t, s, rid, mid, "audio", 4096)

	for _, typ := range []string{"pre-finish", "post-finish"} {
		if code, _ := callHook(h, hookBody(typ, 4096, md)); code != 200 {
			t.Fatalf("%s: status %d", typ, code)
		}
	}
	if len(js.msgs) != 1 {
		t.Fatalf("pre-finish + post-finish must dedup to one event, got %d", len(js.msgs))
	}
	var ev streams.MediaUploaded
	_ = json.Unmarshal(js.msgs[0].Data, &ev)
	devID, _ := report.DeviceID(s.PublicKey())
	if ev.MediaID != mid || ev.ReportID != rid || ev.Kind != "audio" || ev.Size != 4096 ||
		ev.Bucket != "media-incoming" || ev.Key != "upload-1" || ev.DeviceID != devID {
		t.Fatalf("wrong event: %+v", ev)
	}
}

func TestFinishPublishFailureIsAnError(t *testing.T) {
	js := &fakeJS{err: errors.New("down")}
	s, _ := report.NewSigner()
	md := mediaMeta(t, s, uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String(), "photo", 10)
	if code, _ := callHook(newServer(js).TusdHooks(), hookBody("pre-finish", 10, md)); code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 so tusd surfaces the failure, got %d", code)
	}
}
