package api

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDirectPaymentReplayRewriteFailuresCleanTemporaryFile(t *testing.T) {
	for _, failure := range []string{"temp_open", "temp_write", "temp_sync", "rename", "directory_sync"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			now := time.Now().Truncate(time.Second)
			store, _, _, err := openDirectPaymentReplayStore(root, now)
			if err != nil {
				t.Fatal(err)
			}
			defer store.close()
			replays := newPaymentReplaySet(directPaymentReplayWindow, directPaymentReplayCapacity, func() time.Time { return now })
			txid := replayTxID(242)
			replays.claim(txid)
			replays.endDirectAt(txid, true, now, 700_000)
			switch failure {
			case "temp_open":
				store.ops.openTemp = func(path string, flag int, mode os.FileMode) (*os.File, error) {
					file, openErr := os.OpenFile(path, flag, mode)
					if openErr == nil {
						_ = file.Close()
					}
					return nil, errors.New("forced temporary open failure")
				}
			case "temp_write":
				store.ops.writeTemp = func(*os.File, []byte) error { return errors.New("forced temporary write failure") }
			case "temp_sync":
				store.ops.syncTemp = func(*os.File) error { return errors.New("forced temporary sync failure") }
			case "rename":
				store.ops.rename = func(string, string) error { return errors.New("forced rename failure") }
			case "directory_sync":
				store.ops.syncDir = func(string) error { return errors.New("forced directory sync failure") }
			}
			if err := store.rewrite(replays.snapshotDirect(0), replays.snapshotDirect); err == nil {
				t.Fatal("rewrite succeeded with injected failure")
			}
			entries, err := os.ReadDir(store.dir)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := entryNames(entries), []string{directPaymentReplayFileName}; !reflect.DeepEqual(got, want) {
				t.Fatalf("directory entries = %v, want %v", got, want)
			}
		})
	}
}

func TestDirectPaymentReplayRemoveFailureIsCountedAndRetried(t *testing.T) {
	root := t.TempDir()
	var logs bytes.Buffer
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	defer pg.close()
	store := pg.replayStore
	tempPath := filepath.Join(store.dir, directPaymentReplayTempName)
	if err := os.WriteFile(tempPath, []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	remove := store.ops.remove
	failRemove := true
	store.ops.remove = func(path string) error {
		if failRemove {
			return errors.New("forced temporary remove failure")
		}
		return remove(path)
	}
	txid := replayTxID(244)
	pg.replays.claim(txid)
	pg.replays.endDirectAt(txid, true, pg.replays.now(), 700_000)
	now := pg.replayLastCleanup.Add(directPaymentReplayCleanupEvery + time.Second)
	pg.maintainPaymentReplays(now)
	if pg.paymentReplayState() != paymentReplayUnavailable {
		t.Fatalf("state after cleanup failure = %d, want unavailable", pg.paymentReplayState())
	}
	pg.replayCounts.mu.Lock()
	failures := pg.replayCounts.cleanupFailures
	pg.replayCounts.mu.Unlock()
	if failures != 1 || strings.Count(logs.String(), "temporary-file cleanup failed") != 1 || strings.Count(logs.String(), "level=WARN") != 1 {
		t.Fatalf("cleanup failures=%d logs=%q, want 1 and exactly one warning", failures, logs.String())
	}
	if _, err := os.Stat(tempPath); err != nil {
		t.Fatalf("leftover temp missing before retry: %v", err)
	}

	failRemove = false
	pg.maintainPaymentReplays(now.Add(directPaymentReplayRetryEvery))
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatalf("state after successful retry = %d, want available", pg.paymentReplayState())
	}
	entries, err := os.ReadDir(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(entries), []string{directPaymentReplayFileName}; !reflect.DeepEqual(got, want) {
		t.Fatalf("directory entries after retry = %v, want %v", got, want)
	}
}

func TestDirectPaymentReplayDirectorySyncFailureGoesUnavailable(t *testing.T) {
	root := t.TempDir()
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
	})
	defer pg.close()
	store := pg.replayStore
	syncDir := store.ops.syncDir
	store.ops.syncDir = func(string) error { return errors.New("forced directory sync failure") }
	txid := replayTxID(243)
	pg.replays.claim(txid)
	pg.replays.endDirectAt(txid, true, pg.replays.now(), 700_000)
	now := pg.replayLastCleanup.Add(directPaymentReplayCleanupEvery + time.Second)
	pg.maintainPaymentReplays(now)
	if pg.paymentReplayState() != paymentReplayUnavailable {
		t.Fatalf("state after directory sync failure = %d, want unavailable", pg.paymentReplayState())
	}
	assertNoReplayTemp(t, root)
	store.ops.syncDir = syncDir
	pg.maintainPaymentReplays(now.Add(directPaymentReplayRetryEvery))
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatalf("state after directory sync retry = %d, want available", pg.paymentReplayState())
	}
	assertNoReplayTemp(t, root)
}
