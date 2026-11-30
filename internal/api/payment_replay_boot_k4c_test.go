package api

import (
	"bytes"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestDirectPaymentReplayBootReadFailureRetriesLoadWithoutReplacingFile(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	payments := []string{
		signedEFPaying(t, paidOut{testPayeeScript(t), 100}),
		signedEFPaying(t, paidOut{testPayeeScript(t), 101}),
		signedEFPaying(t, paidOut{testPayeeScript(t), 102}),
	}
	path := writeReplayPaymentFile(t, root, now, payments)
	before := replayFileSize(t, path)
	var fault atomic.Bool
	fault.Store(true)
	ops := &directPaymentReplayFileOps{readAt: func(file *os.File, value []byte, offset int64) (int, error) {
		if fault.Load() {
			return 0, errors.New("forced replay read failure")
		}
		return file.ReadAt(value, offset)
	}}
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc,
		DataDir: root, replayFileOps: ops,
	})
	defer pg.close()
	if pg.paymentReplayState() != paymentReplayUnavailable {
		t.Fatalf("boot state = %d, want unavailable", pg.paymentReplayState())
	}
	assertReplayUnavailableResponse(t, serveReplayFailurePayment(t, pg, payments[0]))
	if got := replayFileSize(t, path); got < before {
		t.Fatalf("record file shrank during failed load: %d < %d", got, before)
	}
	if submits.Load() != 0 {
		t.Fatalf("ARC submits before recovery = %d, want 0", submits.Load())
	}

	fault.Store(false)
	pg.maintainPaymentReplays(now.Add(directPaymentReplayRetryEvery))
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatalf("recovery state = %d, want available", pg.paymentReplayState())
	}
	if got := replayFileSize(t, path); got < before {
		t.Fatalf("record file shrank during recovery: %d < %d", got, before)
	}
	for _, payment := range payments {
		txid := paymentReplayTestTxID(t, payment)
		assertReplayPropertyRefusal(t, serveReplayFailurePayment(t, pg, payment), "direct", txid.String(), false)
	}
	if submits.Load() != 0 {
		t.Fatalf("ARC submits after restored replays = %d, want 0", submits.Load())
	}
}

func TestDirectPaymentReplayBootSalvagesBadMagic(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	payments := []string{
		signedEFPaying(t, paidOut{testPayeeScript(t), 100}),
		signedEFPaying(t, paidOut{testPayeeScript(t), 101}),
	}
	path := writeReplayPaymentFile(t, root, now, payments)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("BROKEN!"), 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: root,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	defer pg.close()
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatalf("state = %d, want available", pg.paymentReplayState())
	}
	pg.replayCounts.mu.Lock()
	damaged := pg.replayCounts.damagedHeaders
	pg.replayCounts.mu.Unlock()
	if damaged != 1 || strings.Count(logs.String(), "damaged direct-payment replay header salvaged") != 1 {
		t.Fatalf("damaged headers=%d logs=%q, want 1 and one warning", damaged, logs.String())
	}
	for _, payment := range payments {
		txid := paymentReplayTestTxID(t, payment)
		assertReplayPropertyRefusal(t, serveReplayFailurePayment(t, pg, payment), "direct", txid.String(), false)
	}
}

func TestDirectPaymentReplayBootSalvagesTruncatedHeader(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, directPaymentReplayStoreDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, directPaymentReplayFileName)
	if err := os.WriteFile(path, directPaymentReplayMagic[:7], 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), DataDir: root,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	defer pg.close()
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatalf("state = %d, want available", pg.paymentReplayState())
	}
	pg.replayCounts.mu.Lock()
	damaged := pg.replayCounts.damagedHeaders
	pg.replayCounts.mu.Unlock()
	if damaged != 1 || strings.Count(logs.String(), "kept=0 skipped=0") != 1 {
		t.Fatalf("damaged headers=%d logs=%q, want empty salvage warning", damaged, logs.String())
	}
	if size := replayFileSize(t, path); size != directPaymentReplayHeaderSize {
		t.Fatalf("repaired file size = %d, want %d", size, directPaymentReplayHeaderSize)
	}
}

func TestDirectPaymentReplayBootNewerVersionStaysUnavailableAndUntouched(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Truncate(time.Second)
	payment := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	path := writeReplayPaymentFile(t, root, now, []string{payment})
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{2}, directPaymentReplayHeaderSize-1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: root,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	defer pg.close()
	assertReplayUnavailableResponse(t, serveReplayFailurePayment(t, pg, payment))
	assertReplayFileBytes(t, path, before)
	pg.maintainPaymentReplays(now.Add(directPaymentReplayRetryEvery))
	assertReplayFileBytes(t, path, before)
	if pg.paymentReplayState() != paymentReplayUnavailable {
		t.Fatalf("state after retry = %d, want unavailable", pg.paymentReplayState())
	}
	if submits.Load() != 0 {
		t.Fatalf("ARC submits = %d, want 0", submits.Load())
	}
	if count := strings.Count(logs.String(), "written by a newer release"); count != 1 {
		t.Fatalf("newer-release warnings = %d, want 1; logs=%q", count, logs.String())
	}
}

func writeReplayPaymentFile(t *testing.T, root string, now time.Time, payments []string) string {
	t.Helper()
	store, _, _, err := openDirectPaymentReplayStore(root, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, payment := range payments {
		if err := store.put(persistedPaymentReplay{txid: paymentReplayTestTxID(t, payment), acceptedAt: now, headerTip: 700_000}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, directPaymentReplayStoreDir, directPaymentReplayFileName)
}

func paymentReplayTestTxID(t *testing.T, payment string) chainhash.Hash {
	t.Helper()
	raw, err := hex.DecodeString(payment)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return *tx.TxID()
}

func replayFileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func assertReplayFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("record file changed: got %x, want %x", got, want)
	}
}
