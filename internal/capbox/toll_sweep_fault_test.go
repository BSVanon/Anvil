package capbox

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"
)

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// A periodic sweep failure is logged and never fails the request that ran it.
func TestPeriodicSweepFailureDoesNotFailARequest(t *testing.T) {
	var fail bool
	h := newHarness(t, Options{TollQuoteTTL: time.Minute, TollQuotesPerMinute: 100,
		testSweepError: func() error {
			if fail {
				return errors.New("injected sweep fault")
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
	if !strings.Contains(out.String(), "periodic toll binding sweep failed: injected sweep fault") {
		t.Fatalf("log = %q", out.String())
	}
	h.clock.Advance(tollSweepInterval + time.Second)
	if _, err := h.store.Quote(view.ID, "c"); err != nil {
		t.Fatalf("quote after a failed sweep: %v", err)
	}
}
