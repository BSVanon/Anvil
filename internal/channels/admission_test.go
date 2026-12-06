package channels

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	internals "github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type countingChannelWallet struct {
	KeyWallet
	signatures int
}

func (w *countingChannelWallet) CreateSignature(ctx context.Context, args wallet.CreateSignatureArgs, originator string) (*wallet.CreateSignatureResult, error) {
	w.signatures++
	return w.KeyWallet.CreateSignature(ctx, args, originator)
}

func nextOpen(record *Record, channelByte string, lock uint32) OpenRequest {
	return OpenRequest{
		ChannelID: strings.Repeat(channelByte, 32), PayerIdentityKey: record.PayerIdentityKey,
		DepositTxID: strings.Repeat("45", 32), DepositValue: 10_000, RefundLockTime: lock, Fee: 100,
	}
}

func TestOpenAdmissionCapsBeforeSigningOrWriting(t *testing.T) {
	for name, configure := range map[string]func(*Config){
		"per payer": func(c *Config) { c.MaxPendingPerPayer = 1 },
		"global pending": func(c *Config) {
			c.MaxPendingPerPayer, c.MaxPending = 10, 1
		},
		"all non-terminal": func(c *Config) {
			c.MaxPendingPerPayer, c.MaxPending, c.MaxChannels = 10, 10, 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newChannelFixture(t, 1)
			configure(&fixture.service.config)
			counter := &countingChannelWallet{KeyWallet: fixture.nodeWallet}
			fixture.service.wallet = counter
			request := nextOpen(fixture.record, "46", 150)
			if _, err := fixture.service.Open(fixture.ctx, request); ErrorCode(err) != CodeTooMany {
				t.Fatalf("admission error = %v", err)
			}
			if counter.signatures != 0 {
				t.Fatalf("signed %d refunds after admission refusal", counter.signatures)
			}
			if _, exists := fixture.store.Get(request.ChannelID); exists {
				t.Fatal("refused channel was persisted")
			}
		})
	}
}

func TestExpiredPendingChannelsAreDeletedDurably(t *testing.T) {
	t.Run("unfunded wall clock expiry", func(t *testing.T) {
		fixture := newChannelFixture(t, 1)
		fixture.service.config.OpenExpirySeconds = 10
		fixture.service.now = func() time.Time { return time.Unix(fixture.record.OpenedAt+11, 0) }
		if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "47", 150)); err != nil {
			t.Fatal(err)
		}
		assertChannelDeleted(t, fixture, fixture.channelID)
	})

	t.Run("unconfirmed at refund lock", func(t *testing.T) {
		fixture := newChannelFixture(t, 1)
		fixture.fund()
		fixture.chain.height = fixture.record.RefundLockTime
		if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "48", 200)); err != nil {
			t.Fatal(err)
		}
		assertChannelDeleted(t, fixture, fixture.channelID)
	})
}

func assertChannelDeleted(t *testing.T, fixture *channelFixture, channelID string) {
	t.Helper()
	if _, exists := fixture.store.Get(channelID); exists {
		t.Fatal("expired channel remains in memory")
	}
	if _, err := os.Stat(filepath.Join(fixture.store.dir, channelID+".json")); !os.IsNotExist(err) {
		t.Fatalf("expired channel file still exists: %v", err)
	}
}

func TestFundAndReissueRejectOversizeBEEFBeforeParsing(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.service.config.MaxBEEFBytes = 1
	if _, err := fixture.service.Fund(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, []byte{0, 1}); ErrorCode(err) != CodeTooLarge {
		t.Fatalf("fund oversize error = %v", err)
	}
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, []byte{0, 1}, 0); ErrorCode(err) != CodeTooLarge {
		t.Fatalf("reissue oversize error = %v", err)
	}
}

// Every open prunes expired channels first. Active records are never expiry
// candidates, so the request must not copy their stored BEEFs: the whole open
// path, prune included, has to allocate far less than the BEEF it stores.
func TestOpenPruneAllocationDoesNotScaleWithStoredBEEF(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	const records, beefBytes = 64, 128 << 10
	base, _ := fixture.store.Get(fixture.channelID)
	fixture.store.mu.Lock()
	for i := range records {
		record := cloneRecord(base)
		record.ChannelID = fmt.Sprintf("%064x", 0x1000+i)
		record.State = StateActive
		record.DepositBEEF = make([]byte, beefBytes)
		record.ConfirmationBEEF = make([]byte, beefBytes)
		fixture.store.records[record.ChannelID] = record
	}
	fixture.store.mu.Unlock()
	stored := uint64(records * 2 * beefBytes)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "4a", 150)); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("open with prune allocated %d bytes beside %d bytes of stored BEEF", allocated, stored)
	if allocated >= stored/16 {
		t.Fatalf("open allocation %d is not below 1/16 of the stored BEEF (%d)", allocated, stored/16)
	}
	if got := len(fixture.store.admissionSnapshot()); got != records+2 {
		t.Fatalf("prune removed active channels: %d records remain, want %d", got, records+2)
	}
}

func TestExpiryPruneRechecksStateUnderChannelLock(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	fixture.chain.height = fixture.record.RefundLockTime
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	fixture.service.beforePruneLock = func(record *Record) {
		if record.ChannelID != fixture.channelID {
			return
		}
		fixture.service.beforePruneLock = nil
		if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "49", 200)); err != nil {
		t.Fatal(err)
	}
	record, exists := fixture.store.Get(fixture.channelID)
	if !exists || record.State != StateActive {
		t.Fatalf("prune deleted newly active channel: %+v, exists=%v", record, exists)
	}
}
