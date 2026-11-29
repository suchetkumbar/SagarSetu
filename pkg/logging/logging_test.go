package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactsSensitiveKeysAtAnyDepth(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, "test", "info")

	log.Info("report received",
		slog.Float64("lat", 13.0827),
		slog.Float64("Longitude", 80.2707),
		slog.String("report_id", "r-1"),
		slog.Group("device", slog.String("ip", "10.0.0.1"), slog.String("model", "a10")),
	)

	out := buf.String()
	for _, leaked := range []string{"13.0827", "80.2707", "10.0.0.1"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("sensitive value %q leaked into log: %s", leaked, out)
		}
	}

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log line is not JSON: %v", err)
	}
	if rec["report_id"] != "r-1" {
		t.Errorf("non-sensitive field dropped: %v", rec)
	}
	if rec["service"] != "test" {
		t.Errorf("service tag missing: %v", rec)
	}
	dev, _ := rec["device"].(map[string]any)
	if dev["model"] != "a10" || dev["ip"] != Redacted {
		t.Errorf("nested group not handled: %v", dev)
	}
}

func TestLevelParsing(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithWriter(&buf, "test", "warn")
	log.Info("hidden")
	if buf.Len() != 0 {
		t.Fatalf("info logged at warn level: %s", buf.String())
	}
	log.Warn("shown")
	if buf.Len() == 0 {
		t.Fatal("warn not logged at warn level")
	}
}
