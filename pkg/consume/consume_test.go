package consume

import (
	"errors"
	"testing"
	"time"
)

func TestBackoffDoublesAndCaps(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i, w := range want {
		if got := backoff(uint64(i + 1)); got != w {
			t.Errorf("delivery %d: got %v want %v", i+1, got, w)
		}
	}
	if got := backoff(50); got != time.Minute {
		t.Errorf("must cap at 1m, got %v", got)
	}
}

func TestErrorClassification(t *testing.T) {
	base := errors.New("boom")
	if !IsPermanent(Permanent(base)) {
		t.Error("Permanent not detected")
	}
	if IsPermanent(Retry(base, time.Second)) || IsPermanent(base) {
		t.Error("only Permanent errors are permanent")
	}
	if !errors.Is(Permanent(base), base) || !errors.Is(Retry(base, 0), base) {
		t.Error("wrappers must unwrap to the cause")
	}
}
