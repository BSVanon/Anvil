package api

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDirectPaymentReplayCloseBoundWithBlockedAppendWrite(t *testing.T) {
	root := t.TempDir()
	var logs bytes.Buffer
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	store := pg.replayStore
	started := make(chan struct{})
	release := make(chan struct{})
	writerDone := make(chan struct{})
	store.appendWriter = func(file *os.File, raw []byte) error {
		close(started)
		<-release
		defer close(writerDone)
		return appendPaymentReplayRecord(file, raw)
	}
	txid := replayTxID(240)
	if claim := pg.claimDirectReplay(txid); claim != replayClaimed {
		t.Fatalf("claim = %d, want claimed", claim)
	}
	oldAppendTimeout := directPaymentReplayAppendTimeout
	directPaymentReplayAppendTimeout = 50 * time.Millisecond
	defer func() { directPaymentReplayAppendTimeout = oldAppendTimeout }()
	finished := make(chan struct{})
	go func() {
		pg.finishDirectReplay(txid, true)
		close(finished)
	}()
	<-started
	path := filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	startedClose := time.Now()
	pg.closePaymentReplayStore()
	if elapsed := time.Since(startedClose); elapsed > directPaymentReplayShutdownTimeout+directPaymentReplayMaintenanceStopTimeout+time.Second {
		t.Fatalf("Close took %s, bound is %s", elapsed, directPaymentReplayShutdownTimeout+directPaymentReplayMaintenanceStopTimeout)
	}
	close(release)
	select {
	case <-writerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked append did not finish after release")
	}
	<-finished
	assertReplayFileBytes(t, path, before)
	assertNoReplayTemp(t, root)
}

func TestDirectPaymentReplayCloseBoundWithBlockedMaintenanceSteps(t *testing.T) {
	for _, step := range []string{"temp_write", "temp_sync", "before_rename", "directory_sync"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			ticks := make(chan time.Time, 1)
			var logs bytes.Buffer
			pg := NewPaymentGate(PaymentGateConfig{
				PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
				Logger: slog.New(slog.NewTextHandler(&logs, nil)), replayTicks: ticks,
			})
			store := pg.replayStore
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			block := func() { once.Do(func() { close(started); <-release }) }
			switch step {
			case "temp_write":
				write := store.ops.writeTemp
				store.ops.writeTemp = func(file *os.File, value []byte) error {
					block()
					return write(file, value)
				}
			case "temp_sync":
				syncTemp := store.ops.syncTemp
				store.ops.syncTemp = func(file *os.File) error {
					block()
					return syncTemp(file)
				}
			case "before_rename":
				store.beforeRename = block
			case "directory_sync":
				syncDir := store.ops.syncDir
				store.ops.syncDir = func(dir string) error {
					block()
					return syncDir(dir)
				}
			}
			txid := replayTxID(241)
			pg.replays.claim(txid)
			pg.replays.endDirectAt(txid, true, pg.replays.now(), 700_000)
			ticks <- pg.replayLastCleanup.Add(directPaymentReplayCleanupEvery + time.Second)
			// The tick reaches the step as soon as the maintenance goroutine runs;
			// the bound is the original 2 s, from the tick.
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("maintenance did not reach blocked step")
			}
			path := filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayFileName)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Close is timed inside the goroutine that runs it, from the instruction
			// before the call to the one after, so how long this goroutine took to
			// start, or the test's to wake, is not in the reading. The bounds are the
			// original's: it cannot return before its own maintenance timer with the
			// step still blocked, and not more than a second after it.
			bound := directPaymentReplayMaintenanceStopTimeout + time.Second
			took, began := make(chan time.Duration, 1), make(chan struct{})
			go func() {
				at := time.Now()
				close(began)
				pg.closePaymentReplayStore()
				took <- time.Since(at)
			}()
			<-began
			var elapsed time.Duration
			select {
			case elapsed = <-took:
			case <-time.After(bound):
				t.Fatalf("Close still running %s after it began, bound is %s", bound, bound)
			}
			if elapsed < directPaymentReplayMaintenanceStopTimeout {
				t.Fatalf("Close returned after %s with the step still blocked, before its %s maintenance bound", elapsed, directPaymentReplayMaintenanceStopTimeout)
			}
			if elapsed > bound {
				t.Fatalf("Close took %s, bound is %s", elapsed, bound)
			}
			if count := strings.Count(logs.String(), "shutdown wait expired"); count != 1 {
				t.Fatalf("shutdown warnings = %d, want 1; logs=%q", count, logs.String())
			}
			close(release)
			select {
			case <-pg.replayDone:
			case <-time.After(2 * time.Second):
				t.Fatal("maintenance did not stop after release")
			}
			assertReplayFileBytes(t, path, before)
			assertNoReplayTemp(t, root)
		})
	}
}

func assertNoReplayTemp(t *testing.T, root string) {
	t.Helper()
	tempPath := filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayTempName)
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("temporary file remains: %v", err)
	}
}
