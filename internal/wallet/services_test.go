package wallet

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	sdkchainhash "github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func tmpServices(t *testing.T) *AnvilServices {
	t.Helper()

	hdir, _ := os.MkdirTemp("", "anvil-wallet-headers-*")
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, err := headers.NewTestStore(hdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })

	pdir, _ := os.MkdirTemp("", "anvil-wallet-proofs-*")
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, err := spv.NewProofStore(pdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })

	return NewAnvilServices(hs, ps, nil)
}

func TestServicesCurrentHeight(t *testing.T) {
	svc := tmpServices(t)
	h, err := svc.CurrentHeight(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h != 0 {
		t.Fatalf("expected height 0, got %d", h)
	}
}

func TestServicesIsValidRootForHeight(t *testing.T) {
	svc := tmpServices(t)
	root, _ := sdkchainhash.NewHashFromHex("0000000000000000000000000000000000000000000000000000000000000000")
	valid, err := svc.IsValidRootForHeight(context.Background(), root, 999)
	if err != nil {
		t.Fatal(err)
	}
	if valid {
		t.Fatal("expected invalid for missing height")
	}
}

func TestServicesChainHeaderByHeight(t *testing.T) {
	svc := tmpServices(t)
	hdr, err := svc.ChainHeaderByHeight(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Hash == "" {
		t.Fatal("expected non-empty hash for genesis")
	}
	if hdr.Height != 0 {
		t.Fatalf("expected height 0, got %d", hdr.Height)
	}
}

func TestServicesFindChainTipHeader(t *testing.T) {
	svc := tmpServices(t)
	hdr, err := svc.FindChainTipHeader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Height != 0 {
		t.Fatalf("expected tip height 0, got %d", hdr.Height)
	}
}

// NLockTimeIsFinal is the canonical check against this node's header tip and
// the clock, not a constant true.
func TestServicesNLockTimeIsFinal(t *testing.T) {
	svc := tmpServices(t)
	tip := svc.headerStore.Tip()
	future := uint32(time.Now().Add(time.Hour).Unix())
	for _, tc := range []struct {
		name string
		lock any
		want bool
	}{
		{"zero", uint32(0), true},
		{"height at the tip", tip, true},
		{"height above the tip", tip + 1, false},
		{"time in the past", uint32(500_000_001), true},
		{"time in the future", future, false},
	} {
		final, err := svc.NLockTimeIsFinal(context.Background(), tc.lock)
		if err != nil || final != tc.want {
			t.Fatalf("%s: final=%v, %v; want %v", tc.name, final, err, tc.want)
		}
	}
	locked := transaction.NewTransaction()
	locked.LockTime = tip + 1
	locked.AddInput(&transaction.TransactionInput{SourceTXID: &sdkchainhash.Hash{0x01}, SequenceNumber: 0})
	if final, err := svc.NLockTimeIsFinal(context.Background(), locked); err != nil || final {
		t.Fatalf("a height-locked tx with a non-final input: final=%v, %v; want not final", final, err)
	}
	locked.Inputs[0].SequenceNumber = 0xffffffff
	if final, err := svc.NLockTimeIsFinal(context.Background(), locked); err != nil || !final {
		t.Fatalf("a tx whose inputs are all final: final=%v, %v; want final", final, err)
	}
	if _, err := svc.NLockTimeIsFinal(context.Background(), "zz"); err == nil {
		t.Fatal("an unreadable lock time was accepted")
	}
}

func TestServicesGetStatusForTxIDs(t *testing.T) {
	svc := tmpServices(t)
	// A malformed txid, or an empty list, has no truthful status, so the
	// answer is an error: "unknown" is never a guess.
	for _, txids := range [][]string{{"abc123"}, {}, nil} {
		if result, err := svc.GetStatusForTxIDs(context.Background(), txids); err == nil {
			t.Fatalf("GetStatusForTxIDs(%q) = %+v, want an error", txids, result)
		}
	}
}

func TestServicesRawTxNotFound(t *testing.T) {
	svc := tmpServices(t)
	result, err := svc.RawTx(context.Background(), "nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if result.RawTx != nil {
		t.Fatal("expected nil raw tx for missing txid")
	}
}

func tmpServicesWithBroadcaster(t *testing.T) (*AnvilServices, *txrelay.Mempool) {
	t.Helper()
	hdir, _ := os.MkdirTemp("", "anvil-wallet-headers-*")
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, _ := headers.NewTestStore(hdir)
	t.Cleanup(func() { hs.Close() })

	pdir, _ := os.MkdirTemp("", "anvil-wallet-proofs-*")
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, _ := spv.NewProofStore(pdir)
	t.Cleanup(func() { ps.Close() })

	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, nil, slog.Default())
	return NewAnvilServices(hs, ps, broadcaster), mempool
}

func TestPostFromBEEFActuallyBroadcasts(t *testing.T) {
	svc, mempool := tmpServicesWithBroadcaster(t)

	// Build a minimal transaction and wrap it in a Beef
	tx := transaction.NewTransaction()
	tx.Version = 1
	s, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	tx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      1000,
		LockingScript: s,
	})
	txid := tx.TxID().String()

	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}

	result, err := svc.PostFromBEEF(context.Background(), beef, []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success() {
		t.Fatal("expected success")
	}

	// The tx should now be in the mempool — proving broadcast actually happened
	if !mempool.Has(txid) {
		t.Fatal("tx should be in mempool after PostFromBEEF — broadcast did not happen")
	}
}

func TestPostFromBEEFMissingTx(t *testing.T) {
	svc, _ := tmpServicesWithBroadcaster(t)

	beef := transaction.NewBeef()
	result, err := svc.PostFromBEEF(context.Background(), beef, []string{"nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	// Check that the individual tx result is an error
	if len(result) != 1 {
		t.Fatalf("expected 1 service result, got %d", len(result))
	}
	txResults := result[0].PostedBEEFResult.TxIDResults
	if len(txResults) != 1 {
		t.Fatalf("expected 1 tx result, got %d", len(txResults))
	}
	if txResults[0].Result != wdk.PostedTxIDResultError {
		t.Fatalf("expected error result for missing tx, got %s", txResults[0].Result)
	}
}

func TestPostFromBEEFNoBroadcaster(t *testing.T) {
	svc := tmpServices(t) // no broadcaster
	tx := transaction.NewTransaction()
	tx.Version = 1
	s, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: s})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()})
	if err != nil {
		t.Fatal(err)
	}
	posted := result[0].PostedBEEFResult.TxIDResults[0]
	if posted.Result != wdk.PostedTxIDResultError || posted.Error == nil || posted.Error.Error() != "no broadcaster configured" {
		t.Fatalf("expected ambiguous no-broadcaster result, got %+v", posted)
	}
}
