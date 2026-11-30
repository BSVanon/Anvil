package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

func TestGuidedSyncTimeoutNamesFiveMinutesAndStatusCommand(t *testing.T) {
	out := new(bytes.Buffer)
	result := showHeaderProgress(guidedDeps{out: out, poll: func(string, time.Duration) (int, error) { return 0, errors.New("not ready") }, sleep: func(time.Duration) {}, maxWait: 0}, "http://127.0.0.1:9444/status", "http://127.0.0.1:9444/status")
	if result.synced {
		t.Fatal("timeout reported synced")
	}
	assertContainsAll(t, "timeout", out.String(), []string{"5-minute wait ran out", "curl -s http://127.0.0.1:9444/status"})
}

func TestGuidedHeaderWaitIsWallClockBounded(t *testing.T) {
	start := time.Unix(100, 0)
	now := start
	maxPoll := time.Duration(0)
	deps := guidedDeps{
		out: io.Discard,
		poll: func(_ string, timeout time.Duration) (int, error) {
			if timeout > maxPoll {
				maxPoll = timeout
			}
			now = now.Add(timeout)
			return 0, errors.New("not ready")
		},
		sleep:   func(delay time.Duration) { now = now.Add(delay) },
		now:     func() time.Time { return now },
		maxWait: 5 * time.Minute,
	}
	showHeaderProgress(deps, "http://127.0.0.1:9444/status", "http://127.0.0.1:9444/status")
	if elapsed := now.Sub(start); elapsed != 5*time.Minute {
		t.Fatalf("header wait elapsed=%v want 5m", elapsed)
	}
	if maxPoll > 3*time.Second {
		t.Fatalf("poll timeout=%v exceeds per-poll cap", maxPoll)
	}
}
