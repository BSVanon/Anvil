package capbox

import (
	"bytes"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestCapboxStartupFaultsLogClassesWithoutPaths(t *testing.T) {
	const countPath, sweepPath = "/private/toll/count", "/private/toll/sweep"
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	s, err := Open(filepath.Join(t.TempDir(), "capbox"), Options{
		testCountError: func() error { return errors.New("read " + countPath) },
		testSweepError: func() error { return errors.New("sweep " + sweepPath) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, check := range []struct{ message, path string }{
		{"counting toll bindings failed, new quotes are refused until it succeeds: other", countPath},
		{"startup toll binding sweep failed: other", sweepPath},
	} {
		if !strings.Contains(out.String(), check.message) || strings.Contains(out.String(), check.path) {
			t.Errorf("want %q without its path in %q", check.message, out.String())
		}
	}
}

// A periodic sweep failure is logged and never fails the request that ran it.
func TestPeriodicSweepFailureDoesNotFailARequest(t *testing.T) {
	const sweepError = "injected sweep fault"
	var fail bool
	h := newHarness(t, Options{TollQuoteTTL: time.Minute, TollQuotesPerMinute: 100,
		testSweepError: func() error {
			if fail {
				return errors.New(sweepError)
			}
			return nil
		}})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1), tollItem(2))
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(discardWriter{}) })
	fail = true
	h.clock.Advance(tollSweepInterval + time.Second)
	if _, _, err := h.store.getRecord(view.ID); err != nil {
		t.Fatalf("getRecord after a failed sweep: %v", err)
	}
	if !strings.Contains(out.String(), "periodic toll binding sweep failed: other") || strings.Contains(out.String(), sweepError) {
		t.Fatalf("log = %q", out.String())
	}
	h.clock.Advance(tollSweepInterval + time.Second)
	if _, err := h.store.Quote(view.ID, "c"); err != nil {
		t.Fatalf("quote after a failed sweep: %v", err)
	}
}
