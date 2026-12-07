package federation

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestAdvertiser_RevokeAdvertisements_OneActionSpendsEveryAdvert(t *testing.T) {
	w := &recordingWallet{stubWallet: newStubWallet(t)}
	a := &Advertiser{Wallet: w, HostingURL: "https://anvil-a.test"}
	ads := []*oa.Advertisement{
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: validFakeBEEFWithMarker(t, 1)},
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_beta", Beef: validFakeBEEFWithMarker(t, 2)},
	}
	_, err := a.RevokeAdvertisements(ads)
	if !errors.Is(err, errCreateActionStub) {
		t.Fatalf("CreateAction error = %v, want stub", err)
	}
	if w.calls != 1 || len(w.lastArgs.Inputs) != 2 {
		t.Fatalf("CreateAction calls=%d inputs=%d, want one call with two inputs", w.calls, len(w.lastArgs.Inputs))
	}
	for i, want := range []string{"Revoke a SHIP advertisement for tm_alpha", "Revoke a SHIP advertisement for tm_beta"} {
		if got := w.lastArgs.Inputs[i].InputDescription; got != want {
			t.Fatalf("input %d description = %q, want %q", i, got, want)
		}
	}
	merged, err := transaction.NewBeefFromBytes(w.lastArgs.InputBEEF)
	if err != nil {
		t.Fatal(err)
	}
	for i, ad := range ads {
		_, _, txid, err := transaction.ParseBeef(ad.Beef)
		if err != nil || txid == nil || merged.FindTransactionByHash(txid) == nil {
			t.Fatalf("merged input BEEF lacks advertisement %d: txid=%v err=%v", i, txid, err)
		}
	}
}

type recordingWallet struct {
	*stubWallet
	calls    int
	lastArgs wallet.CreateActionArgs
}

var errCreateActionStub = errors.New("recordingWallet: stub")

func (r *recordingWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	r.calls++
	r.lastArgs = args
	return nil, errCreateActionStub
}

type canonicalRevokeWallet struct {
	*stubWallet
	signable *transaction.Transaction
}

func (w *canonicalRevokeWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	inputs, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		txid := input.Outpoint.Txid
		tx.AddInput(&transaction.TransactionInput{
			SourceTXID: &txid, SourceTxOutIndex: input.Outpoint.Index,
			SourceTransaction: inputs.FindTransactionByHash(&txid), SequenceNumber: transaction.DefaultSequenceNumber,
		})
	}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{0x51})})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	body, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	w.signable = tx
	return &wallet.CreateActionResult{SignableTransaction: &wallet.SignableTransaction{Tx: body, Reference: []byte("revoke")}}, nil
}

func (w *canonicalRevokeWallet) SignAction(_ context.Context, args wallet.SignActionArgs, _ string) (*wallet.SignActionResult, error) {
	for index, spend := range args.Spends {
		unlocking := script.Script(spend.UnlockingScript)
		w.signable.Inputs[index].UnlockingScript = &unlocking
	}
	beef, err := transaction.NewBeefFromTransaction(w.signable)
	if err != nil {
		return nil, err
	}
	body, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	return &wallet.SignActionResult{Tx: body}, nil
}

func TestAdvertiser_RevokeAdvertisements_ReturnsOneTransactionSpendingEveryAdvert(t *testing.T) {
	w := &canonicalRevokeWallet{stubWallet: newStubWallet(t)}
	a := &Advertiser{Wallet: w, HostingURL: "https://anvil-a.test"}
	ads := []*oa.Advertisement{
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: validFakeBEEFWithMarker(t, 3)},
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_beta", Beef: validFakeBEEFWithMarker(t, 4)},
	}
	store := NewSHIPStorage(newTestDB(t))
	for i, ad := range ads {
		_, _, txid, err := transaction.ParseBeef(ad.Beef)
		if err != nil || txid == nil {
			t.Fatalf("advertisement %d txid=%v err=%v", i, txid, err)
		}
		if err := store.StoreSHIPRecord(context.Background(), hex.EncodeToString(txid[:]), 0, "identity", a.HostingURL, ad.TopicOrService); err != nil {
			t.Fatal(err)
		}
	}
	tagged, err := a.RevokeAdvertisements(ads)
	if err != nil {
		t.Fatal(err)
	}
	_, revoke, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || revoke == nil || len(revoke.Inputs) != 2 {
		t.Fatalf("revoke transaction=%v err=%v, want two inputs", revoke, err)
	}
	for i, ad := range ads {
		_, _, txid, parseErr := transaction.ParseBeef(ad.Beef)
		if parseErr != nil || txid == nil || revoke.Inputs[i].SourceTXID == nil || !revoke.Inputs[i].SourceTXID.IsEqual(txid) {
			t.Fatalf("input %d does not spend advertisement: txid=%v err=%v", i, txid, parseErr)
		}
	}
	if !reflect.DeepEqual(tagged.Topics, []string{"tm_ship"}) {
		t.Fatalf("topics = %v, want [tm_ship]", tagged.Topics)
	}
	lookupService := ship.NewLookupService(store)
	for i, input := range revoke.Inputs {
		outpoint := &transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
		if err := lookupService.OutputSpent(context.Background(), &engine.OutputSpent{Outpoint: outpoint, Topic: "tm_ship", InputIndex: uint32(i)}); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := store.FindAll(context.Background(), nil, nil, nil)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("local advertisements after one revoke = %v, err=%v", remaining, err)
	}
}

func validFakeBEEF(t *testing.T) []byte { return validFakeBEEFWithMarker(t, 0) }

func validFakeBEEFWithMarker(t *testing.T, marker byte) []byte {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{0x01, marker})})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAdvertiser_RevokeAdvertisements_RejectsInvalidInputs(t *testing.T) {
	a := &Advertiser{Wallet: newStubWallet(t), HostingURL: "https://anvil-x.test"}
	if _, err := a.RevokeAdvertisements(nil); err == nil {
		t.Fatal("expected error for nil ad list")
	}
	if _, err := a.RevokeAdvertisements([]*oa.Advertisement{}); err == nil {
		t.Fatal("expected error for empty ad list")
	}
	if _, err := a.RevokeAdvertisements([]*oa.Advertisement{nil}); err == nil {
		t.Fatal("expected error for nil ad entry")
	}
}

func TestAdvertiser_RevokeAdvertisements_SkipsAdvertsWithNoBEEF(t *testing.T) {
	w := &recordingWallet{stubWallet: newStubWallet(t)}
	a := &Advertiser{Wallet: w, HostingURL: "https://anvil-a.test"}
	orphan := &oa.Advertisement{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_orphan"}
	real := &oa.Advertisement{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_stale", Beef: validFakeBEEFWithMarker(t, 7)}
	if _, err := a.RevokeAdvertisements([]*oa.Advertisement{orphan, real}); !errors.Is(err, errCreateActionStub) {
		t.Fatalf("error = %v, want the stub's, so the real advert was reached", err)
	}
	if w.calls != 1 || len(w.lastArgs.Inputs) != 1 || w.lastArgs.Inputs[0].InputDescription != "Revoke a SLAP advertisement for ls_stale" {
		t.Fatalf("calls=%d inputs=%+v, want one call spending only the real advert", w.calls, w.lastArgs.Inputs)
	}

	w.calls = 0
	tagged, err := a.RevokeAdvertisements([]*oa.Advertisement{orphan, {Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_orphan"}})
	if !errors.Is(err, ErrNoSpendableAdvertisements) || len(tagged.Beef) != 0 || w.calls != 0 {
		t.Fatalf("all orphans: tagged=%d bytes err=%v calls=%d, want the no-spendable sentinel and no wallet call", len(tagged.Beef), err, w.calls)
	}
}
