package main

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

func captureEngineLog(t *testing.T, repeatLimit int) (*syncBuffer, *goodneighbour.RepeatHandler) {
	t.Helper()
	previousSlog, previousRepeats := slog.Default(), engineRepeats
	previousWriter, previousFlags := log.Writer(), log.Flags()
	output := &syncBuffer{}
	log.SetOutput(output)
	_, repeats := installEngineLog(repeatLimit)
	t.Cleanup(func() {
		slog.SetDefault(previousSlog)
		engineRepeats = previousRepeats
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	return output, repeats
}

func TestGASPRunOutcomesThroughEngineLog(t *testing.T) {
	const limitSecs = 1
	for _, test := range []struct {
		name string
		mode string
		want []string
	}{
		{"own deadline", "deadline", []string{"level=WARN", `msg="GASP sync run reached its time limit. The next run continues"`, "limit_secs=1", "completed=2", "failed=1", "backing_off=3", "root_precheck_refused=4", "quota_skipped=5"}},
		{"parent cancel", "parent-cancel", nil},
		{"parent cancel during final pull", "parent-cancel-final-pull", nil},
		{"parent deadline", "parent-deadline", nil},
		{"request deadline", "request-deadline", nil},
		{"normal", "normal", []string{"level=INFO", `msg="GASP sync run completed"`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, _ := captureEngineLog(t, 20)
			tracker := gaspstatus.New(0)
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.mode == "parent-deadline" {
				var cancelDeadline context.CancelFunc
				parent, cancelDeadline = context.WithDeadline(parent, time.Now().Add(-time.Second))
				defer cancelDeadline()
			}
			runGASPOnce(parent, slog.Default(), tracker, "StartGASPSync", limitSecs, true, func(runCtx context.Context, stats *gaspRunStats) error {
				switch test.mode {
				case "parent-cancel":
					cancel()
				case "parent-cancel-final-pull":
					cancel()
					stats.failed++
					return nil
				case "deadline":
					*stats = gaspRunStats{completed: 2, failed: 1, backingOff: 3, precheckRefused: 4, quotaSkipped: 5}
				case "request-deadline":
					return context.DeadlineExceeded
				case "normal":
					return nil
				}
				<-runCtx.Done()
				return runCtx.Err()
			})
			got := output.String()
			if len(test.want) == 0 {
				if got != "" {
					t.Errorf("expected a quiet run, got %s", got)
				}
			} else {
				if strings.Count(got, "\n") != 1 {
					t.Errorf("expected one outcome line, got %q", got)
				}
				for _, want := range test.want {
					if !strings.Contains(got, want) {
						t.Errorf("outcome missing %q: %q", want, got)
					}
				}
			}
			if synced := tracker.Snapshot().InitialSyncDone; synced != (test.mode == "normal") {
				t.Errorf("initial sync done=%v after %s", synced, test.name)
			}
		})
	}
}

func TestGASPRunDeadlineKeepsInFlightSHIPLookupQuiet(t *testing.T) {
	output, _ := captureEngineLog(t, 20)
	requests := make(chan string, 1)
	host := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			t.Errorf("read lookup request: %v", err)
			return
		}
		requests <- req.Method + " " + req.URL.Path
		select {
		case <-req.Context().Done():
		case <-t.Context().Done():
		}
	}))
	t.Cleanup(host.Close)
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{
		HostOverrides: map[string][]string{"ls_ship": {host.URL}},
		Facilitator:   &peerhygiene.BoundedFacilitator{Client: host.Client()},
	})
	tracker := gaspstatus.New(0)
	runGASPOnce(t.Context(), slog.Default(), tracker, "StartGASPSync", 1, true, func(ctx context.Context, _ *gaspRunStats) error {
		_, err := resolver.Query(ctx, &lookup.LookupQuestion{Service: "ls_ship", Query: []byte(`{"topics":["tm_test"]}`)})
		return err
	})
	select {
	case request := <-requests:
		if request != "POST /lookup" {
			t.Errorf("unexpected lookup request: %s", request)
		}
	default:
		t.Fatal("SHIP host never received the lookup request")
	}
	got := output.String()
	const limitWarning = `level=WARN msg="GASP sync run reached its time limit. The next run continues"`
	if strings.Contains(got, "Error querying host") || strings.Count(got, limitWarning) != 1 {
		t.Fatalf("want a quiet host cancellation and one time-limit warning, got %s", got)
	}
}

func TestGASPRunRecordsSuccessWhenDeadlineFiresAtCompletion(t *testing.T) {
	output, _ := captureEngineLog(t, 20)
	tracker := gaspstatus.New(0)
	synctest.Test(t, func(t *testing.T) {
		runGASPOnce(t.Context(), slog.Default(), tracker, "StartGASPSync", 1, true, func(ctx context.Context, stats *gaspRunStats) error {
			stats.note(false, nil)
			// The pull is complete. Make the deadline fire before the caller can record the result.
			<-ctx.Done()
			return nil
		})
	})
	if !tracker.Snapshot().InitialSyncDone {
		t.Error("successful run did not stamp initial sync")
	}
	if got := output.String(); !strings.Contains(got, `level=INFO msg="GASP sync run completed"`) || strings.Contains(got, "time limit") {
		t.Errorf("want a completion line, got %s", got)
	}
}

func TestInstalledEngineLogLowersOnlyOutsideHostFailures(t *testing.T) {
	output, repeats := captureEngineLog(t, 1)
	failure := errors.New("offline")
	for _, message := range []string{"Error querying host", "Error querying tracker: https://tracker.invalid", "RequestNode failed"} {
		for range 3 {
			slog.Default().With("topic", "tm_test").Error(message, "error", failure)
		}
	}
	slog.Error("RequestNode failed locally", "error", failure)
	slog.Error("failed to find output in Lookup", "error", context.Canceled)
	slog.Error("RequestNode failed", "error", context.DeadlineExceeded)
	repeats.FlushSummaries(t.Context())
	got := output.String()
	for _, want := range []string{
		`level=WARN msg="Error querying host" topic=tm_test error=offline`,
		`level=WARN msg="Error querying tracker: https://tracker.invalid" topic=tm_test error=offline`,
		`level=WARN msg="RequestNode failed" topic=tm_test error=offline`,
		`level=WARN msg="suppressed `,
		`level=ERROR msg="RequestNode failed locally" error=offline`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q: %s", want, got)
		}
	}
	if strings.Count(got, "level=ERROR") != 1 || strings.Contains(got, "failed to find output in Lookup") || strings.Contains(got, "context deadline exceeded") {
		t.Errorf("unexpected ERROR or cancellation output: %s", got)
	}
}
