package capbox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

// TestDerivedScriptEqualsOwnersLockForSelf proves the node's derivation is
// the one the owner's wallet makes with its own key: the script the node
// derives from public data equals LockForSelf with the anyone key as sender.
func TestDerivedScriptEqualsOwnersLockForSelf(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	owner := priv.PubKey().ToDERHex()
	item := tollItem(5)
	got, err := deriveTollScript(owner, item)
	if err != nil {
		t.Fatal(err)
	}
	keyID, ok := tollKeyID(item)
	if !ok {
		t.Fatal("item is not a key ID")
	}
	_, anyone := sdk.AnyoneKey()
	want, err := brc29.LockForSelf(brc29.PubHex(anyone.ToDERHex()), keyID, sdk.NewKeyDeriver(priv))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(*want)) {
		t.Fatalf("derived script %x, owner's LockForSelf %x", got, []byte(*want))
	}
	other, err := deriveTollScript(testOwner(t), item)
	if err != nil || bytes.Equal(other, got) {
		t.Fatalf("a different owner derived the same script (err=%v)", err)
	}
}

func TestTollKeyIDFormatRefusedAtPublishAndAttach(t *testing.T) {
	good := base64.StdEncoding.EncodeToString([]byte("part"))
	long := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 65))
	bad := []string{
		" ", good, good + " ", " " + good, good + "  " + good, good + " " + good + " " + good,
		good + " !!!!", "!!!! " + good, good + " " + long, long + " " + good,
		"AB== " + good, // non-canonical padding bits
		strings.TrimRight(good, "=") + " " + good, // unpadded
		good + "\t" + good,
		good + " " + strings.Repeat("QQ==", 60), // oversize
	}
	for _, item := range bad {
		h := newHarness(t, Options{})
		owner := testOwner(t)
		view, pool := paidTollQueue(t, h, owner, tollItem(1))
		_ = view
		if _, err := h.store.PublishItems(owner, pool, [][]byte{[]byte(item)}); !errors.Is(err, ErrTollScriptInvalid) {
			t.Errorf("publish %q: %v", item, err)
		}
		plain := newPool(t, h.store, owner)
		{
			if _, err := h.store.PublishItems(owner, plain, [][]byte{[]byte(item)}); err != nil {
				t.Fatalf("plain pool publish %q: %v", item, err)
			}
			if _, _, err := h.store.Create(owner, QueueOptions{
				Mode: ptr(ModePaid), TollSats: ptr(uint64(1)), TollPoolID: ptr(plain),
			}); !errors.Is(err, ErrTollScriptInvalid) {
				t.Errorf("attach pool holding %q: %v", item, err)
			}
		}
	}
	// The same key ID twice is refused at publish and at attach.
	h := newHarness(t, Options{})
	owner := testOwner(t)
	_, pool := paidTollQueue(t, h, owner, tollItem(1))
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollItem(1)}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("republished key ID: %v", err)
	}
	plain := newPool(t, h.store, owner)
	if _, err := h.store.PublishItems(owner, plain, [][]byte{tollItem(2), tollItem(2)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(1)), TollPoolID: ptr(plain),
	}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("attach pool repeating a key ID: %v", err)
	}
}

func TestTollSendDeliversNodeSetReceipt(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(3))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(quote.Script, tollDerived(t, owner, 3)) {
		t.Fatalf("quoted script %x is not the derived script", quote.Script)
	}
	// The toll output is not the node-fee output and not the first output.
	paid := []PaidOutput{
		{Index: 0, Script: []byte{0x51}, Satoshis: 1},
		{Index: 1, Script: []byte{0x52}, Satoshis: 10},
		{Index: 2, Script: quote.Script, Satoshis: 31},
	}
	if _, err := h.store.SendPaid(PaidSendRequest{
		TxID: testTxID, ID: view.ID, QuoteID: quote.ID, Body: []byte("hello"), PaidOutputs: paid, NodeFeeOutput: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if h.sink.count() != 1 {
		t.Fatalf("delivered = %d", h.sink.count())
	}
	keyID, _ := tollKeyID(tollItem(3))
	want := TollReceipt{
		TxID: testTxID, Vout: 2, Satoshis: 31,
		DerivationPrefix: keyID.DerivationPrefix, DerivationSuffix: keyID.DerivationSuffix,
		SenderIdentityKey: anyoneIdentityKey(),
	}
	got := h.sink.messages[0].Toll
	if got == nil || *got != want {
		t.Fatalf("receipt = %+v, want %+v", got, want)
	}
	if got.SenderIdentityKey != "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" {
		t.Fatalf("sender identity key = %s, want the anyone public key", got.SenderIdentityKey)
	}
}

func TestTollSendNeedsTransactionIDAndPlainPaidSendCarriesNoReceipt(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(3))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SendPaid(PaidSendRequest{
		TxID: "not-a-txid", ID: view.ID, QuoteID: quote.ID, Body: []byte("x"), NodeFeeOutput: 0,
		PaidOutputs: paidTollOutput(quote.Script, 25),
	}); !errors.Is(err, ErrTollUnpaid) || h.sink.count() != 0 {
		t.Fatalf("toll send without a transaction ID: err=%v delivered=%d", err, h.sink.count())
	}

	free := newHarness(t, Options{})
	freeView, _, err := free.store.Create(owner, QueueOptions{Mode: ptr(ModePaid)})
	if err != nil {
		t.Fatal(err)
	}
	freeQuote, err := free.store.Quote(freeView.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := free.store.SendPaid(PaidSendRequest{
		TxID: testTxID, ID: freeView.ID, QuoteID: freeQuote.ID, Body: []byte("no toll"),
	}); err != nil {
		t.Fatal(err)
	}
	if free.sink.count() != 1 || free.sink.messages[0].Toll != nil {
		t.Fatalf("no-toll paid send: delivered=%d receipt=%+v", free.sink.count(), free.sink.messages[0].Toll)
	}
}
