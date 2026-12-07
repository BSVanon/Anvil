package federation

import (
	"context"
	"testing"

	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// childOfParent builds an advertisement-shaped transaction that spends the
// given parent, then returns it as a BEEF carrying the parent as an ancestor.
func childOfParent(t *testing.T, parent *transaction.Transaction, marker byte) []byte {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: parent.TxID(), SourceTxOutIndex: 0,
		SourceTransaction: parent, SequenceNumber: transaction.DefaultSequenceNumber,
	})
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

func sharedParent() *transaction.Transaction {
	parent := transaction.NewTransaction()
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: script.NewFromBytes([]byte{0x51})})
	return parent
}

type captureInputBEEFWallet struct {
	*canonicalRevokeWallet
	out *[]byte
}

func (c *captureInputBEEFWallet) CreateAction(ctx context.Context, args wallet.CreateActionArgs, o string) (*wallet.CreateActionResult, error) {
	*c.out = args.InputBEEF
	return c.canonicalRevokeWallet.CreateAction(ctx, args, o)
}

// Adverts that share an ancestor transaction must merge into one input BEEF in
// which the ancestor appears once, and the revoke must still spend every advert.
func TestAdvertiser_RevokeAdvertisements_SharedAncestorMergesOnce(t *testing.T) {
	parent := sharedParent()
	var captured []byte
	cw := &captureInputBEEFWallet{canonicalRevokeWallet: &canonicalRevokeWallet{stubWallet: newStubWallet(t)}, out: &captured}
	a := &Advertiser{Wallet: cw, HostingURL: "https://anvil-a.test"}
	ads := []*oa.Advertisement{
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: childOfParent(t, parent, 1)},
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_beta", Beef: childOfParent(t, parent, 2)},
	}
	tagged, err := a.RevokeAdvertisements(ads)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := transaction.NewBeefFromBytes(captured)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(merged.Transactions); got != 3 {
		t.Fatalf("merged input BEEF has %d transactions, want 3 (two adverts plus one shared ancestor)", got)
	}
	if merged.FindTransactionByHash(parent.TxID()) == nil {
		t.Fatal("merged input BEEF lacks the shared ancestor")
	}
	_, revoke, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || revoke == nil || len(revoke.Inputs) != 2 {
		t.Fatalf("revoke transaction=%v err=%v, want two inputs", revoke, err)
	}
	for i, ad := range ads {
		_, _, txid, perr := transaction.ParseBeef(ad.Beef)
		if perr != nil || txid == nil || !revoke.Inputs[i].SourceTXID.IsEqual(txid) {
			t.Fatalf("input %d does not spend advert %d", i, i)
		}
		if revoke.Inputs[i].UnlockingScript == nil || len(*revoke.Inputs[i].UnlockingScript) == 0 {
			t.Fatalf("input %d is unsigned", i)
		}
	}
}

// reorderingWallet returns a signable transaction whose inputs are in the
// reverse of the requested order, as a real wallet is free to do.
type reorderingWallet struct {
	*canonicalRevokeWallet
	spends map[uint32]wallet.SignActionSpend
}

func (r *reorderingWallet) CreateAction(ctx context.Context, args wallet.CreateActionArgs, o string) (*wallet.CreateActionResult, error) {
	rev := make([]wallet.CreateActionInput, len(args.Inputs))
	for i, in := range args.Inputs {
		rev[len(args.Inputs)-1-i] = in
	}
	args.Inputs = rev
	return r.canonicalRevokeWallet.CreateAction(ctx, args, o)
}

func (r *reorderingWallet) SignAction(ctx context.Context, args wallet.SignActionArgs, o string) (*wallet.SignActionResult, error) {
	r.spends = args.Spends
	return r.canonicalRevokeWallet.SignAction(ctx, args, o)
}

// The revoke must locate each advert input where the wallet actually put it.
func TestAdvertiser_RevokeAdvertisements_WalletReordersInputs(t *testing.T) {
	rw := &reorderingWallet{canonicalRevokeWallet: &canonicalRevokeWallet{stubWallet: newStubWallet(t)}}
	a := &Advertiser{Wallet: rw, HostingURL: "https://anvil-a.test"}
	ads := []*oa.Advertisement{
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: validFakeBEEFWithMarker(t, 5)},
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_beta", Beef: validFakeBEEFWithMarker(t, 6)},
		{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_gamma", Beef: validFakeBEEFWithMarker(t, 7)},
	}
	tagged, err := a.RevokeAdvertisements(ads)
	if err != nil {
		t.Fatal(err)
	}
	_, revoke, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || revoke == nil || len(revoke.Inputs) != len(ads) {
		t.Fatalf("revoke transaction=%v err=%v, want %d inputs", revoke, err, len(ads))
	}
	if len(rw.spends) != len(ads) {
		t.Fatalf("SignAction got %d spends, want %d (one per distinct wallet input index)", len(rw.spends), len(ads))
	}
	for i, ad := range ads {
		_, _, txid, perr := transaction.ParseBeef(ad.Beef)
		if perr != nil || txid == nil {
			t.Fatal(perr)
		}
		want := len(ads) - 1 - i // the wallet reversed the order
		if !revoke.Inputs[want].SourceTXID.IsEqual(txid) {
			t.Fatalf("advert %d is not at reordered input %d", i, want)
		}
		spend, ok := rw.spends[uint32(want)]
		if !ok || len(spend.UnlockingScript) == 0 {
			t.Fatalf("no unlocking script supplied for input %d (advert %d)", want, i)
		}
	}
}
