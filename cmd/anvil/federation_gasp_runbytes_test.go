package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
)

// One run fetches at most overlay.gasp_max_run_bytes of nodes over everything
// it pulls. The cap on one root's graph does not bound that: a peer serving
// many roots, each under its own cap, could keep a run downloading until its
// time limit. Past the limit the run ends, ends the way its time limit does (no
// pair counts as failed for the backoff), and what was admitted before stays.
func TestGASPRunEndsAtItsByteLimit(t *testing.T) {
	f := newTravFixture(t, 6)
	firstRoots := gaspNodeSize(f.remote.nodes[f.roots[0]]) + gaspNodeSize(f.remote.nodes[f.parent]) + gaspNodeSize(f.remote.nodes[f.grand]) +
		gaspNodeSize(f.remote.nodes[f.roots[1]])
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var runErr error
	var stats *gaspRunStats
	ctx := withGASPRunByteLimit(t.Context(), int64(firstRoots))
	runGASPOnce(ctx, logger, gaspstatus.New(0), "test", 60, true, func(runCtx context.Context, s *gaspRunStats) error {
		stats = s
		runErr, _ = f.runStorage(runCtx, t, f.storage)
		return runErr
	})
	admitted := 0
	for _, root := range f.roots {
		if f.storage.finalized[root] {
			admitted++
		}
	}
	if admitted == 0 || admitted >= len(f.roots) {
		t.Fatalf("%d of %d roots were admitted under a limit of two roots' bytes (page error %v)", admitted, len(f.roots), runErr)
	}
	if !errors.Is(runErr, errGASPRunBytesReached) {
		t.Fatalf("the run ended with %v, want the byte-limit cause", runErr)
	}
	if stats == nil || !strings.Contains(logs.String(), "byte limit") {
		t.Fatalf("the run's end was not logged: %s", logs.String())
	}
}

// A limit nothing reaches changes nothing.
func TestGASPRunUnderItsByteLimitSyncsEverything(t *testing.T) {
	f := newTravFixture(t, 6)
	runGASPOnce(t.Context(), slog.Default(), gaspstatus.New(0), "test", 60, true, func(runCtx context.Context, s *gaspRunStats) error {
		err, _ := f.runStorage(runCtx, t, f.storage)
		return err
	})
	for _, root := range f.roots {
		if !f.storage.finalized[root] {
			t.Fatalf("root %s was not admitted under the default byte limit", root)
		}
	}
}
