package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type faultSweepPlan[T any] struct {
	SeedDir     string
	Attempt     faultProcessAttempt
	Kind        faultKind
	AllowNoCuts bool
	Observe     func(*testing.T, string) T
	CheckClean  func(*testing.T, faultProcessResult, T, T)
	CheckCut    func(*testing.T, faultReplay[T]) error
	CheckSends  func(*testing.T, []faultStep, []faultEvent)
	Network     *faultNetwork
}

type faultReplay[T any] struct {
	Cut                     int
	Step                    faultStep
	Before, Clean, Replayed T
	Result                  faultProcessResult
}

func faultSweep[T any](t *testing.T, plan faultSweepPlan[T]) error {
	t.Helper()
	before := plan.Observe(t, faultCloneDir(t, plan.SeedDir))
	run := func(dir string, kind faultKind, cut int, trace []faultStep) faultProcessResult {
		t.Helper()
		offset := 0
		if plan.Network != nil {
			offset = plan.Network.eventCount()
		}
		result := plan.Attempt.run(t, dir, kind, cut, trace)
		if plan.CheckSends != nil {
			var events []faultEvent
			if plan.Network != nil {
				events = plan.Network.eventsSince(offset)
			}
			plan.CheckSends(t, result.Steps, events)
		}
		return result
	}
	cleanDir := faultCloneDir(t, plan.SeedDir)
	clean := run(cleanDir, faultNoFault, 0, nil)
	after := plan.Observe(t, cleanDir)
	plan.CheckClean(t, clean, before, after)
	var result error
	cuts := 0
	for i, step := range clean.Steps {
		if plan.Kind == faultFullDisk && step != faultBeforeWrite && step != faultBeforeSync {
			continue
		}
		cuts++
		dir := faultCloneDir(t, plan.SeedDir)
		cut := run(dir, plan.Kind, i+1, clean.Steps)
		replayed := plan.Observe(t, dir)
		result = faultKeepViolation(result, plan.CheckCut(t, faultReplay[T]{
			Cut: i + 1, Step: step, Before: before, Clean: after, Replayed: replayed, Result: cut,
		}))
	}
	if cuts == 0 && !plan.AllowNoCuts {
		return fmt.Errorf("fault sweep has no eligible cut steps: %v", clean.Steps)
	}
	t.Logf("traced %d steps: %v", len(clean.Steps), clean.Steps)
	return result
}

// A case supplies the expected peer-side rows for the observed trace prefix.
func faultAssertSweepSends(t *testing.T, expected, events []faultEvent) {
	t.Helper()
	var observed []faultEvent
	for _, event := range events {
		if event.Kind == "arc-send" || event.Kind == "ship-send" {
			observed = append(observed, event)
		}
	}
	require.True(t, slices.Equal(expected, observed), "fault trace differs from the peer-side send ledger: want %v, got %v", expected, observed)
}

func faultCloneDir(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(src)))
	return dir
}

// Read persisted engine state before the runtime has a chance to recover it.
func faultInterruptedStore(t *testing.T, dir string) (*anvilstorage.Storage, func()) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), &opt.Options{ReadOnly: true})
	require.NoError(t, err)
	closeDB := sync.OnceFunc(func() { require.NoError(t, db.Close()) })
	t.Cleanup(closeDB)
	return anvilstorage.New(db), closeDB
}
