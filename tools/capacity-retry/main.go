// Command capacity-retry applies the OpenTofu config in infra/oci until Oracle
// grants Always Free Ampere capacity. "Out of host capacity" is a normal,
// transient answer for A1 shapes in busy regions, so it waits and tries again.
// Any other error stops it.
//
// Every attempt plans first and refuses a plan that would delete or replace
// anything: a retry loop must only ever create.
//
//	go run ./tools/capacity-retry -dir infra/oci -interval 10m
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

type outcome int

const (
	applied outcome = iota
	noCapacity
	throttled
	failed
)

// classify reads tofu's output after a failed apply.
func classify(output string) outcome {
	o := strings.ToLower(output)
	switch {
	case strings.Contains(o, "out of host capacity"), strings.Contains(o, "out of capacity"), strings.Contains(o, "outofcapacity"):
		return noCapacity
	case strings.Contains(o, "toomanyrequests"), strings.Contains(o, "429-"):
		return throttled
	default:
		return failed
	}
}

type planJSON struct {
	ResourceChanges []struct {
		Address string `json:"address"`
		Change  struct {
			Actions []string `json:"actions"`
		} `json:"change"`
	} `json:"resource_changes"`
}

// destructive lists resources the plan would delete (including replacements).
func destructive(planJSONBytes []byte) ([]string, error) {
	var p planJSON
	if err := json.Unmarshal(planJSONBytes, &p); err != nil {
		return nil, fmt.Errorf("parse plan: %w", err)
	}
	var out []string
	for _, rc := range p.ResourceChanges {
		for _, a := range rc.Change.Actions {
			if a == "delete" {
				out = append(out, rc.Address)
				break
			}
		}
	}
	return out, nil
}

func main() {
	dir := flag.String("dir", "infra/oci", "OpenTofu working directory")
	interval := flag.Duration("interval", 10*time.Minute, "wait between attempts (plus up to 20% jitter)")
	maxAttempts := flag.Int("max-attempts", 0, "stop after this many attempts (0 = until it works)")
	tofu := flag.String("tofu", "tofu", "OpenTofu binary")
	flag.Parse()

	if os.Getenv("TF_VAR_state_passphrase") == "" {
		fail(errors.New("TF_VAR_state_passphrase is not set"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	planFile := filepath.Join(*dir, "capacity-retry.tfplan")
	defer func() { _ = os.Remove(planFile) }()

	for attempt := 1; *maxAttempts == 0 || attempt <= *maxAttempts; attempt++ {
		fmt.Printf("\n=== attempt %d at %s ===\n", attempt, time.Now().Format(time.RFC3339))
		res, err := try(ctx, *tofu, *dir, filepath.Base(planFile))
		if err != nil {
			fail(err)
		}
		switch res {
		case applied:
			fmt.Println("applied: the instance exists. Run `tofu output` in", *dir)
			return
		case failed:
			fail(errors.New("apply failed with an error other than capacity; see output above"))
		}
		wait := *interval
		if res == throttled {
			wait *= 2
		}
		wait += time.Duration(rand.Int64N(int64(wait) / 5)) //nolint:gosec // jitter, not security
		fmt.Printf("no capacity yet (%s); next attempt in %s\n", map[outcome]string{noCapacity: "out of host capacity", throttled: "throttled"}[res], wait.Round(time.Second))
		select {
		case <-ctx.Done():
			fmt.Println("interrupted")
			return
		case <-time.After(wait):
		}
	}
	fail(fmt.Errorf("gave up after %d attempts", *maxAttempts))
}

func try(ctx context.Context, tofu, dir, planFile string) (outcome, error) {
	code, _, err := run(ctx, tofu, dir, true, "plan", "-input=false", "-no-color", "-detailed-exitcode", "-out="+planFile)
	if err != nil {
		return failed, err
	}
	switch code {
	case 0:
		fmt.Println("plan: no changes")
		return applied, nil
	case 2: // changes present
	default:
		return failed, fmt.Errorf("plan failed (exit %d)", code)
	}

	_, js, err := run(ctx, tofu, dir, false, "show", "-json", planFile)
	if err != nil {
		return failed, err
	}
	if del, err := destructive(js); err != nil {
		return failed, err
	} else if len(del) > 0 {
		return failed, fmt.Errorf("refusing to apply: the plan deletes or replaces %v; apply by hand if that is intended", del)
	}

	code, out, err := run(ctx, tofu, dir, true, "apply", "-input=false", "-no-color", planFile)
	if err != nil {
		return failed, err
	}
	if code == 0 {
		return applied, nil
	}
	return classify(string(out)), nil
}

// run executes tofu, optionally echoing its output, and returns the exit code.
func run(ctx context.Context, tofu, dir string, echo bool, args ...string) (int, []byte, error) {
	cmd := exec.CommandContext(ctx, tofu, args...) //nolint:gosec // operator-supplied binary and fixed args
	cmd.Dir = dir
	var buf bytes.Buffer
	var w io.Writer = &buf
	if echo {
		w = io.MultiWriter(&buf, os.Stdout)
	}
	cmd.Stdout = w
	cmd.Stderr = w
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), buf.Bytes(), nil
	}
	if err != nil {
		return -1, buf.Bytes(), fmt.Errorf("%s %s: %w", tofu, args[0], err)
	}
	return 0, buf.Bytes(), nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "capacity-retry:", err)
	os.Exit(1)
}
