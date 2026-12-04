package publication

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func testTaggedBEEF(t *testing.T, marker int) overlay.TaggedBEEF {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{
		LockingScript: script.NewFromBytes([]byte{0x02, byte(marker), byte(marker >> 8)}),
		Satoshis:      uint64(marker) + 1,
	})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return overlay.TaggedBEEF{Beef: body, Topics: []string{"tm_ship"}}
}

func TestLedgerRetriesPerTrackerAndPersistsProgress(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ledger, err := Open(dir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(testTaggedBEEF(t, 1), overlay.ProtocolSHIP, []string{"https://first.invalid/", "https://second.invalid", "https://first.invalid"}); err != nil {
		t.Fatal(err)
	}
	localCalls := 0
	remoteCalls := map[string]int{}
	refused := errors.New("refused")
	err = ledger.Retry(context.Background(), func(context.Context, Entry) error {
		localCalls++
		return nil
	}, func(_ context.Context, _ Entry, tracker string) error {
		remoteCalls[tracker]++
		if tracker == "https://first.invalid" {
			return refused
		}
		return nil
	})
	if !errors.Is(err, refused) {
		t.Fatalf("first retry error = %v, want refusal", err)
	}
	if localCalls != 1 || remoteCalls["https://first.invalid"] != 1 || remoteCalls["https://second.invalid"] != 1 {
		t.Fatalf("first retry local=%d remote=%v", localCalls, remoteCalls)
	}

	reopened, err := Open(dir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.entries) != 1 || !reopened.entries[0].LocalSubmitted || len(reopened.entries[0].RemainingTrackers) != 1 || reopened.entries[0].RemainingTrackers[0] != "https://first.invalid" {
		t.Fatalf("persisted progress = %+v", reopened.entries)
	}
	if err := reopened.Retry(context.Background(), func(context.Context, Entry) error {
		t.Fatal("locally submitted transaction was submitted again")
		return nil
	}, func(_ context.Context, _ Entry, tracker string) error {
		remoteCalls[tracker]++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if remoteCalls["https://first.invalid"] != 2 || remoteCalls["https://second.invalid"] != 1 {
		t.Fatalf("retry calls = %v", remoteCalls)
	}
	if pending, err := reopened.PendingCount(); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v, want empty ledger", pending, err)
	}
}

func TestLedgerResumesLocalSubmissionBeforeRemoteDelivery(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	ledger, err := Open(dir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(testTaggedBEEF(t, 2), overlay.ProtocolSHIP, []string{"https://tracker.invalid"}); err != nil {
		t.Fatal(err)
	}
	localFailure := errors.New("local admission failed")
	err = ledger.Retry(context.Background(), func(context.Context, Entry) error {
		return localFailure
	}, func(context.Context, Entry, string) error {
		t.Fatal("remote delivery ran before local admission")
		return nil
	})
	if !errors.Is(err, localFailure) {
		t.Fatalf("local retry error = %v", err)
	}
	if count, err := ledger.UnsubmittedCount(); err != nil || count != 1 {
		t.Fatalf("unsubmitted=%d err=%v, want one", count, err)
	}
	reopened, err := Open(dir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	order := make([]string, 0, 2)
	if err := reopened.Retry(context.Background(), func(context.Context, Entry) error {
		order = append(order, "local")
		return nil
	}, func(context.Context, Entry, string) error {
		order = append(order, "remote")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(order, ","); got != "local,remote" {
		t.Fatalf("resume order = %q", got)
	}
}

func TestLedgerIsBoundedAndExpires(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ledger, err := Open(dir, logger, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	var oldest string
	for i := 0; i <= MaxEntries; i++ {
		tagged := testTaggedBEEF(t, i)
		id, err := ledger.Add(tagged, overlay.ProtocolSHIP, []string{"https://tracker.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldest = id
		}
		now = now.Add(time.Second)
	}
	if len(ledger.entries) != MaxEntries {
		t.Fatalf("entries=%d want %d", len(ledger.entries), MaxEntries)
	}
	for _, entry := range ledger.entries {
		if entry.TxID == oldest {
			t.Fatal("oldest entry was not dropped at the bound")
		}
	}
	if !strings.Contains(logs.String(), "dropping oldest entry") {
		t.Fatalf("bound warning missing: %q", logs.String())
	}
	now = now.Add(Expiry + time.Second)
	if pending, err := ledger.PendingCount(); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v after expiry", pending, err)
	}
	if !strings.Contains(logs.String(), "expired after seven days") {
		t.Fatalf("expiry warning missing: %q", logs.String())
	}
}

func TestPendingOlderThanIgnoresFreshAndExpiredEntries(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ledger, err := Open(dir, nil, func() time.Time { return now.Add(-2 * time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(testTaggedBEEF(t, 3), overlay.ProtocolSHIP, []string{"https://tracker.invalid"}); err != nil {
		t.Fatal(err)
	}
	count, err := PendingOlderThan(dir, WarningAge, now)
	if err != nil || count != 1 {
		t.Fatalf("old pending count=%d err=%v", count, err)
	}
	count, err = PendingOlderThan(dir, WarningAge, now.Add(Expiry))
	if err != nil || count != 0 {
		t.Fatalf("expired pending count=%d err=%v", count, err)
	}
}
