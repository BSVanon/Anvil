package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestPublishWorkDirectorySafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix ownership and mode rules do not apply on Windows")
	}
	t.Run("symlinked-work-directory", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		target := t.TempDir()
		if err := os.Symlink(target, f.opts.work); err != nil {
			t.Fatal(err)
		}
		if err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps); err == nil || !strings.Contains(err.Error(), "not a real directory") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("group-writable-work-directory", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		if err := os.MkdirAll(f.opts.work, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f.opts.work, 0770); err != nil {
			t.Fatal(err)
		}
		if err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps); err == nil || !strings.Contains(err.Error(), "group or others") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("symlinked-journal", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		if err := os.MkdirAll(f.opts.work, 0700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(filepath.Dir(f.opts.work), "target-journal")
		if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(f.opts.work, "publish-journal.json")); err != nil {
			t.Fatal(err)
		}
		if err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("symlinked-sidecar", func(t *testing.T) {
		f, _, journal, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		dir := filepath.Join(f.opts.work, publishSidecarDirectory)
		path := sidecarPath(dir, journal.Transactions[1].Txid)
		target := filepath.Join(f.opts.work, "saved-sidecar")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		err := assertPublishRefusedBeforePrompt(t, f)
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("error=%v", err)
		}
	})
}

func TestPublishWorkDirectoryCreatesAndSyncsEachMissingLevel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory sync is a no-op off Unix")
	}
	root := t.TempDir()
	work := filepath.Join(root, "missing", "nested")
	store := newJournalStorage()
	var synced []string
	store.syncParentDir = func(path string) error {
		synced = append(synced, path)
		return nil
	}
	if err := ensurePrivatePublishDirectory(work, store.syncParent); err != nil {
		t.Fatal(err)
	}
	want := []string{root, filepath.Join(root, "missing")}
	if len(synced) != len(want) {
		t.Fatalf("synced parents=%v want %v", synced, want)
	}
	for i := range want {
		if synced[i] != want[i] {
			t.Fatalf("synced parents=%v want %v", synced, want)
		}
	}
	for _, path := range []string{filepath.Join(root, "missing"), work} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("directory %s mode/info: %v %v", path, info, err)
		}
	}
}

func TestPublishDurabilityFailureOrdering(t *testing.T) {
	t.Run("work-root-parent-sync-fails-before-journal-or-prompt", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory sync is a no-op off Unix")
		}
		f := newPublishFixture(t, 2_000_000)
		store := newJournalStorage()
		workParent := filepath.Dir(f.opts.work)
		store.fault = func(point, path string) error {
			if point == "sync-parent-directory" && path == workParent {
				return errors.New("injected work-root parent sync failure")
			}
			return nil
		}
		f.deps.journalStore = store
		var out bytes.Buffer
		err := runReleasePublish(t.Context(), f.opts, &out, f.deps)
		if err == nil || !strings.Contains(err.Error(), workParent) || !strings.Contains(err.Error(), "injected work-root parent sync failure") {
			t.Fatalf("error=%v; want parent path %q", err, workParent)
		}
		if _, statErr := os.Lstat(filepath.Join(f.opts.work, "publish-journal.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("journal exists after work-root parent sync failure: %v", statErr)
		}
		if f.submits != 0 || strings.Contains(out.String(), "Type PUBLISH") {
			t.Fatalf("parent sync failure reached prompt/submit: output=%q submits=%d", out.String(), f.submits)
		}
	})
	t.Run("failed-sidecar-write-leaves-no-journal", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		store := newJournalStorage()
		store.fault = func(point, path string) error {
			if point == "write-file" && strings.HasSuffix(path, ".ef") {
				return errors.New("injected sidecar write failure")
			}
			return nil
		}
		f.deps.journalStore = store
		var out bytes.Buffer
		err := runReleasePublish(t.Context(), f.opts, &out, f.deps)
		if err == nil || !strings.Contains(err.Error(), "injected sidecar") {
			t.Fatalf("error=%v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(f.opts.work, "publish-journal.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("journal exists after sidecar failure: %v", statErr)
		}
		if f.submits != 0 || strings.Contains(out.String(), "Type PUBLISH") {
			t.Fatalf("sidecar failure reached prompt/submit: output=%q submits=%d", out.String(), f.submits)
		}
	})
	t.Run("first-journal-directory-sync-fails-before-prompt", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		store := newJournalStorage()
		store.syncDir = func(path string) error {
			if path == f.opts.work {
				return errors.New("injected first journal directory sync failure")
			}
			return syncPublishDirectory(path)
		}
		f.deps.journalStore = store
		var out bytes.Buffer
		err := runReleasePublish(t.Context(), f.opts, &out, f.deps)
		if err == nil || !strings.Contains(err.Error(), "first journal directory sync") {
			t.Fatalf("error=%v", err)
		}
		if f.submits != 0 || strings.Contains(out.String(), "Type PUBLISH") {
			t.Fatalf("journal sync failure reached prompt/submit: output=%q submits=%d", out.String(), f.submits)
		}
	})
	t.Run("state-directory-sync-stops-before-next-submit", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		store := newJournalStorage()
		workSyncs := 0
		store.syncDir = func(path string) error {
			if path == f.opts.work {
				workSyncs++
				if workSyncs == 2 {
					return errors.New("injected state directory sync failure")
				}
			}
			return syncPublishDirectory(path)
		}
		f.deps.journalStore = store
		calls := 0
		f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
			calls++
			tx, err := transaction.NewTransactionFromBytes(ef)
			if err != nil {
				return nil, err
			}
			return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "MINED"}, nil
		}
		err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps)
		if err == nil || !strings.Contains(err.Error(), "state directory sync") {
			t.Fatalf("error=%v", err)
		}
		if calls != 1 {
			t.Fatalf("submits=%d want 1", calls)
		}
	})
}
