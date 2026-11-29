package service

import (
	"testing"
	"time"
)

func TestMemoryLimitFrom(t *testing.T) {
	cases := map[string]int64{
		"":           0,
		"abc":        0,
		"-5":         0,
		"1000":       900,
		"67108864":   60397974, // 64Mi -> ~57.6Mi (integer math: n/10*9)
		"9223372036": 8301034827,
	}
	for in, want := range cases {
		if got := MemoryLimitFrom(in); got != want {
			t.Errorf("MemoryLimitFrom(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	if got := parseDuration("", 5*time.Second); got != 5*time.Second {
		t.Errorf("default not used: %v", got)
	}
	if got := parseDuration("0s", 5*time.Second); got != 0 {
		t.Errorf("zero must be allowed (tests, local dev): %v", got)
	}
	if got := parseDuration("-1s", 5*time.Second); got != 5*time.Second {
		t.Errorf("negative must fall back to default: %v", got)
	}
}
