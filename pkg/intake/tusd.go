package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

// Size limits per media kind. Phones compress before uploading (ADR-0012), so
// these are generous upper bounds, not targets. tusd also enforces -max-size.
var MaxMediaBytes = map[string]int64{
	"photo": 5 << 20,
	"audio": 5 << 20,
	"video": 50 << 20,
}

// Upload-Metadata keys the phone must send on tus creation.
const (
	MetaReportID  = "report_id"
	MetaMediaID   = "media_id"
	MetaKind      = "kind"
	MetaDeviceKey = "device_key"
	MetaSignature = "sig" // base64 DER ECDSA over report.MediaSigningString(...)
)

// tusd v2 HTTP hook wire types (pkg/hooks). Field names are tusd's Go
// struct names, which is what its JSON uses.
type hookRequest struct {
	Type  string `json:"Type"`
	Event struct {
		Upload struct {
			ID             string            `json:"ID"`
			Size           int64             `json:"Size"`
			SizeIsDeferred bool              `json:"SizeIsDeferred"`
			MetaData       map[string]string `json:"MetaData"`
			Storage        map[string]string `json:"Storage"`
		} `json:"Upload"`
	} `json:"Event"`
}

type hookHTTPResponse struct {
	StatusCode int               `json:"StatusCode,omitempty"`
	Body       string            `json:"Body,omitempty"`
	Header     map[string]string `json:"Header,omitempty"`
}

type hookResponse struct {
	HTTPResponse hookHTTPResponse `json:"HTTPResponse,omitempty"`
	RejectUpload bool             `json:"RejectUpload,omitempty"`
}

// TusdHooks handles tusd's HTTP hooks (internal listener only):
//
//   - pre-create: authorise the upload. It must be bound to a report, signed by
//     the reporting device, and within size limits. Rejected uploads store
//     nothing.
//   - pre-finish and post-finish: publish media.uploaded. pre-finish blocks the
//     final PATCH, so a publish failure is visible to the client; post-finish
//     is a second attempt. JetStream dedup (Nats-Msg-Id = media_id) collapses
//     the pair to one event.
func (s *Server) TusdHooks() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hookRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad hook payload", http.StatusBadRequest)
			return
		}
		switch req.Type {
		case "pre-create":
			s.preCreate(w, &req)
		case "pre-finish", "post-finish":
			s.finished(r.Context(), w, &req)
		default:
			s.hooks.WithLabelValues(req.Type, "ignored").Inc()
			writeJSON(w, http.StatusOK, hookResponse{})
		}
	})
}

func (s *Server) reject(w http.ResponseWriter, hook string, code int, reason string) {
	s.hooks.WithLabelValues(hook, "rejected").Inc()
	b, _ := json.Marshal(errorBody{Error: reason})
	writeJSON(w, http.StatusOK, hookResponse{
		RejectUpload: true,
		HTTPResponse: hookHTTPResponse{StatusCode: code, Body: string(b), Header: map[string]string{"Content-Type": "application/json"}},
	})
}

func (s *Server) preCreate(w http.ResponseWriter, req *hookRequest) {
	u := req.Event.Upload
	md := u.MetaData
	reportID, mediaID, kind := md[MetaReportID], md[MetaMediaID], md[MetaKind]

	switch {
	case u.SizeIsDeferred:
		s.reject(w, req.Type, http.StatusBadRequest, "Upload-Length is required")
		return
	case !report.ValidID(reportID) || !report.ValidID(mediaID) || reportID == mediaID:
		s.reject(w, req.Type, http.StatusBadRequest, "report_id and media_id must be distinct UUIDs")
		return
	case !report.MediaKinds[kind]:
		s.reject(w, req.Type, http.StatusBadRequest, "kind must be photo, video or audio")
		return
	case u.Size <= 0 || u.Size > MaxMediaBytes[kind]:
		s.reject(w, req.Type, http.StatusRequestEntityTooLarge, fmt.Sprintf("%s uploads must be 1..%d bytes", kind, MaxMediaBytes[kind]))
		return
	}
	signed := report.MediaSigningString(mediaID, reportID, kind, u.Size)
	if err := report.Verify(md[MetaDeviceKey], signed, md[MetaSignature]); err != nil {
		s.reject(w, req.Type, http.StatusUnauthorized, "upload signature verification failed")
		return
	}
	s.hooks.WithLabelValues(req.Type, "accepted").Inc()
	writeJSON(w, http.StatusOK, hookResponse{})
}

func (s *Server) finished(ctx context.Context, w http.ResponseWriter, req *hookRequest) {
	u := req.Event.Upload
	md := u.MetaData
	deviceID, err := report.DeviceID(md[MetaDeviceKey])
	if err != nil {
		// pre-create already verified this, so it can't happen for a real upload.
		s.reject(w, req.Type, http.StatusBadRequest, "bad device key")
		return
	}
	ev, _ := json.Marshal(streams.MediaUploaded{
		V: 1, MediaID: md[MetaMediaID], ReportID: md[MetaReportID], DeviceID: deviceID,
		Kind: md[MetaKind], Size: u.Size,
		Bucket: u.Storage["Bucket"], Key: u.Storage["Key"], UploadID: u.ID,
		FinishedAt: s.Now().UTC(),
	})
	msg := nats.NewMsg(streams.SubjectMediaUploaded)
	msg.Data = ev
	msg.Header.Set(jetstream.MsgIDHeader, md[MetaMediaID])

	pctx, cancel := context.WithTimeout(ctx, s.PublishTimeout)
	defer cancel()
	if _, err := s.JS.PublishMsg(pctx, msg, jetstream.WithExpectStream(streams.Media)); err != nil {
		s.hooks.WithLabelValues(req.Type, "publish_failed").Inc()
		s.Log.Error("media event publish failed", slog.String("media_id", md[MetaMediaID]), slog.String("hook", req.Type), slog.Any("err", err))
		// A non-2xx makes tusd treat the hook as failed; for pre-finish the
		// client sees an error. post-finish is the second attempt.
		http.Error(w, "publish failed", http.StatusServiceUnavailable)
		return
	}
	s.hooks.WithLabelValues(req.Type, "published").Inc()
	writeJSON(w, http.StatusOK, hookResponse{})
}
