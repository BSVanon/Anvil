package api

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestUsedPaymentRecordContainsOnlyTxIDAndExpiryMetadata(t *testing.T) {
	typeOf := reflect.TypeOf(persistedPaymentReplay{})
	want := []string{"txid", "acceptedAt", "headerTip"}
	if typeOf.NumField() != len(want) {
		t.Fatalf("used-payment record has %d fields, want txid plus two expiry inputs", typeOf.NumField())
	}
	for i, name := range want {
		if typeOf.Field(i).Name != name {
			t.Fatalf("used-payment field %d=%q, want %q", i, typeOf.Field(i).Name, name)
		}
	}
	if directPaymentReplayRecordSize != chainhash.HashSize+8+4+4 {
		t.Fatalf("used-payment record size=%d, want txid, time/block expiry inputs, and checksum", directPaymentReplayRecordSize)
	}
}

func TestDirectPaymentReplayFileGrowthIsExactAcross200Cycles(t *testing.T) {
	const (
		cycles          = 200
		recordsPerCycle = 32
	)
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	tip := uint32(800_000)
	store, records, skipped, err := openDirectPaymentReplayStore(root, now)
	if err != nil || len(records) != 0 || skipped != 0 {
		t.Fatalf("open empty record: records=%d skipped=%d err=%v", len(records), skipped, err)
	}
	defer store.close()
	set := newPaymentReplaySet(directPaymentReplayWindow, directPaymentReplayCapacity, func() time.Time { return now }, func() uint32 { return tip })
	wantSize := int64(directPaymentReplayHeaderSize + recordsPerCycle*directPaymentReplayRecordSize)
	var steadySize int64
	for cycle := 0; cycle < cycles; cycle++ {
		if cycle > 0 {
			now = now.Add(directPaymentReplayCeiling + time.Second)
			tip += directPaymentReplayBlocks
		}
		for i := 0; i < recordsPerCycle; i++ {
			txid := replayTxID(cycle*recordsPerCycle + i + 1)
			if set.claim(txid) != replayClaimed {
				t.Fatalf("cycle %d: txid %d was not claimable", cycle+1, i)
			}
			set.endDirectAt(txid, true, now, tip)
			if err := store.put(persistedPaymentReplay{txid: txid, acceptedAt: now, headerTip: tip}); err != nil {
				t.Fatal(err)
			}
		}
		snapshot := set.snapshotDirect(0)
		if len(snapshot.records) != recordsPerCycle {
			t.Fatalf("cycle %d live records = %d, want %d", cycle+1, len(snapshot.records), recordsPerCycle)
		}
		if err := store.rewrite(snapshot, set.snapshotDirect); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(store.path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != wantSize {
			t.Fatalf("cycle %d size = %d, want header %d + %d records * %d = %d", cycle+1, info.Size(), directPaymentReplayHeaderSize, recordsPerCycle, directPaymentReplayRecordSize, wantSize)
		}
		if cycle == 0 {
			steadySize = info.Size()
		} else if info.Size() != steadySize {
			t.Fatalf("cycle %d steady size = %d, first cycle was %d", cycle+1, info.Size(), steadySize)
		}
	}
	entries, err := os.ReadDir(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != directPaymentReplayFileName {
		t.Fatalf("record directory entries = %v, want only %q", entryNames(entries), directPaymentReplayFileName)
	}
	t.Logf("%d cycles x %d new records: steady file size %d bytes", cycles, recordsPerCycle, steadySize)
}

func TestDirectPaymentReplayRewriteKeepsConcurrentAcceptances(t *testing.T) {
	root := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	tip := uint32(800_000)
	store, _, _, err := openDirectPaymentReplayStore(root, now)
	if err != nil {
		t.Fatal(err)
	}
	set := newPaymentReplaySet(directPaymentReplayWindow, 1_000, func() time.Time { return now }, func() uint32 { return tip })
	first := replayTxID(1)
	set.claim(first)
	set.endDirectAt(first, true, now, tip)
	if err := store.put(persistedPaymentReplay{txid: first, acceptedAt: now, headerTip: tip}); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	store.beforeFinal = func() { close(started); <-release }
	done := make(chan error, 1)
	go func() {
		snapshot := set.snapshotDirect(0)
		done <- store.rewrite(snapshot, set.snapshotDirect)
	}()
	<-started
	const concurrent = 128
	for i := 0; i < concurrent; i++ {
		txid := replayTxID(i + 2)
		set.claim(txid)
		set.endDirectAt(txid, true, now, tip)
		if err := store.put(persistedPaymentReplay{txid: txid, acceptedAt: now, headerTip: tip}); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	reopened, records, skipped, err := openDirectPaymentReplayStore(root, now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	if skipped != 0 || len(records) != concurrent+1 {
		t.Fatalf("reopen records=%d skipped=%d, want %d and 0", len(records), skipped, concurrent+1)
	}
	restored := newPaymentReplaySet(directPaymentReplayWindow, 1_000, func() time.Time { return now }, func() uint32 { return tip })
	restored.restore(records)
	for i := 1; i <= concurrent+1; i++ {
		if got := restored.claim(replayTxID(i)); got != replayAccepted {
			t.Fatalf("accepted txid %d reopened as claim %d", i, got)
		}
	}
}

func TestDirectPaymentReplayMaintenanceIsHourlyAndSkipsCleanFile(t *testing.T) {
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: t.TempDir(),
	})
	defer pg.close()
	base := pg.replayLastCleanup
	rewrites := 0
	pg.replayStore.beforeFinal = func() { rewrites++ }
	pg.maintainPaymentReplays(base.Add(directPaymentReplayCleanupEvery - time.Second))
	if rewrites != 0 {
		t.Fatal("maintenance rewrote before the hourly interval")
	}
	txid := replayTxID(9000)
	acceptedAt := pg.replays.now()
	pg.replays.claim(txid)
	pg.replays.endDirectAt(txid, true, acceptedAt, 0)
	if err := pg.replayStore.put(persistedPaymentReplay{txid: txid, acceptedAt: acceptedAt}); err != nil {
		t.Fatal(err)
	}
	pg.maintainPaymentReplays(base.Add(directPaymentReplayCleanupEvery))
	if rewrites != 1 {
		t.Fatalf("hourly dirty rewrites = %d, want 1", rewrites)
	}
	pg.maintainPaymentReplays(base.Add(2 * directPaymentReplayCleanupEvery))
	if rewrites != 1 {
		t.Fatalf("clean-file rewrites = %d, want the second hourly pass skipped", rewrites)
	}
}

func TestDirectPaymentReplayBootSkipsMalformedRecordsAndRepairsTail(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	store, _, _, err := openDirectPaymentReplayStore(root, now)
	if err != nil {
		t.Fatal(err)
	}
	valid := persistedPaymentReplay{txid: replayTxID(1), acceptedAt: now, headerTip: 700_000}
	if err := store.put(valid); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayFileName), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	badCRC := encodePaymentReplayRecord(persistedPaymentReplay{txid: replayTxID(2), acceptedAt: now, headerTip: 700_000})
	badCRC[len(badCRC)-1] ^= 0xff
	zero := encodePaymentReplayRecord(persistedPaymentReplay{acceptedAt: now, headerTip: 700_000})
	// Boot judges "future" against its own wall clock, which has moved on from
	// now (truncated to the second above) by however long setup took. A record
	// a second past the five-minute tolerance is inside it once that has taken
	// a second, so the record sits an hour ahead; the boundary itself is
	// pinned against a fixed clock in TestDecodePaymentReplayRecordFutureTolerance.
	future := encodePaymentReplayRecord(persistedPaymentReplay{txid: replayTxID(3), acceptedAt: now.Add(time.Hour), headerTip: 700_000})
	for _, raw := range [][]byte{badCRC[:], zero[:], future[:], {1, 2, 3, 4, 5, 6, 7}} {
		if err := writeAll(file, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	staleTemp := filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayTempName)
	if err := os.WriteFile(staleTemp, []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
		HeaderTip: func() uint32 { return 700_000 }, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	pg.replayCounts.mu.Lock()
	skipped := pg.replayCounts.malformedRecords
	pg.replayCounts.mu.Unlock()
	if skipped != 3 || strings.Count(logs.String(), "invalid direct-payment replay records skipped") != 1 {
		t.Fatalf("malformed records=%d logs=%q, want 3 and one warning", skipped, logs.String())
	}
	if _, err := os.Stat(staleTemp); !os.IsNotExist(err) {
		t.Fatalf("stale temporary file remains: %v", err)
	}
	later := persistedPaymentReplay{txid: replayTxID(4), acceptedAt: now, headerTip: 700_000}
	pg.replays.claim(later.txid)
	pg.replays.endDirectAt(later.txid, true, later.acceptedAt, later.headerTip)
	if err := pg.replayStore.put(later); err != nil {
		t.Fatal(err)
	}
	pg.close()
	reopened, records, skippedAgain, err := openDirectPaymentReplayStore(root, now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	if skippedAgain != 0 || len(records) != 2 {
		t.Fatalf("repaired reopen records=%d skipped=%d, want 2 and 0", len(records), skippedAgain)
	}
	for _, record := range records {
		if record.headerTip != 700_000 {
			t.Fatalf("reopened txid %s tip=%d, want 700000", record.txid, record.headerTip)
		}
	}
	info, _ := os.Stat(reopened.path)
	if (info.Size()-directPaymentReplayHeaderSize)%directPaymentReplayRecordSize != 0 {
		t.Fatalf("repaired file size %d is not record-aligned", info.Size())
	}
}

// TestDecodePaymentReplayRecordFutureTolerance pins the five-minute tolerance
// for records stamped ahead of the clock, against a clock the test holds.
func TestDecodePaymentReplayRecordFutureTolerance(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, test := range []struct {
		name       string
		acceptedAt time.Time
		want       bool
	}{
		{"now", now, true},
		{"at the tolerance", now.Add(5 * time.Minute), true},
		{"one second past the tolerance", now.Add(5*time.Minute + time.Second), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := encodePaymentReplayRecord(persistedPaymentReplay{txid: replayTxID(7), acceptedAt: test.acceptedAt, headerTip: 700_000})
			if _, ok := decodePaymentReplayRecord(raw[:], now); ok != test.want {
				t.Fatalf("decode accepted=%v, want %v", ok, test.want)
			}
		})
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}
