package federation

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

var nonceCounter atomic.Uint32

// nonceWallet mints distinct transactions for repeated adverts: a unique
// trailing output, and optionally a parent transaction spent by the advert so
// the BEEF holds more than one transaction.
type nonceWallet struct {
	*e2eAdWallet
	withParent bool
}

func (w *nonceWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	tx := transaction.NewTransaction()
	if w.withParent {
		parent := transaction.NewTransaction()
		pl := script.Script{0x6a, 0x04, byte(nonceCounter.Add(1)), 0xaa, 0xbb, 0xcc}
		parent.AddOutput(&transaction.TransactionOutput{LockingScript: &pl, Satoshis: 1})
		ptxid := parent.TxID()
		tx.Inputs = append(tx.Inputs, &transaction.TransactionInput{SourceTXID: ptxid, SourceTxOutIndex: 0, SourceTransaction: parent, SequenceNumber: 0xffffffff})
	}
	for _, out := range args.Outputs {
		ls := script.Script(out.LockingScript)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &ls, Satoshis: out.Satoshis})
	}
	n := nonceCounter.Add(1)
	nonce := script.Script{0x6a, 0x04, byte(n), byte(n >> 8), 0x5a, 0xa5}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &nonce})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	b, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	return &wallet.CreateActionResult{Tx: b}, nil
}

type surplusFixture struct {
	t      *testing.T
	adv    *Advertiser
	store  *anvilstorage.Storage
	lookup engine.LookupService
}

func newSurplusFixture(t *testing.T) *surplusFixture {
	t.Helper()
	db := newTestDB(t)
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	shipStore := NewSHIPStorage(db)
	adv := &Advertiser{
		Wallet:       &nonceWallet{e2eAdWallet: &e2eAdWallet{pw: pw}},
		HostingURL:   "https://anvil-a.test",
		SHIPStore:    shipStore,
		SLAPStore:    NewSLAPStorage(db),
		AnvilStorage: store,
	}
	return &surplusFixture{t: t, adv: adv, store: store, lookup: ship.NewLookupService(shipStore)}
}

// mint admits one SHIP advert through the library lookup. With withBeef false
// the record is stored but the output (and its BEEF) is not.
func (f *surplusFixture) mint(name string, withBeef bool) transaction.Outpoint {
	f.t.Helper()
	ctx := context.Background()
	tagged, err := f.adv.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: name}})
	if err != nil {
		f.t.Fatal(err)
	}
	beef, tx, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		f.t.Fatal(err)
	}
	txid := tx.TxID()
	if withBeef {
		ingress := provenance.WithIngress(ctx, provenance.IngressMember)
		if err := f.store.InsertOutputs(ingress, "tm_ship", txid, []uint32{0}, nil, beef, nil); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := f.lookup.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: "tm_ship", OutputIndex: 0, AtomicBEEF: tagged.Beef}); err != nil {
		f.t.Fatal(err)
	}
	return transaction.Outpoint{Txid: *txid, Index: 0}
}

func hostedAll(string) bool { return true }

func setClock(t *testing.T, fn func() time.Time) {
	t.Helper()
	orig := clock
	t.Cleanup(func() { clock = orig })
	clock = fn
}

func subjectOf(t *testing.T, ad *oa.Advertisement) *transaction.Outpoint {
	t.Helper()
	_, _, subject, err := transaction.ParseBeef(ad.Beef)
	if err != nil || subject == nil {
		t.Fatalf("advert BEEF subject: %v, %v", subject, err)
	}
	return &transaction.Outpoint{Txid: *subject, Index: ad.OutputIndex}
}

// The newest stored record has no BEEF, so it is not a live advert; the older
// live one is the only live record and is kept, with nothing else revoked.
func TestSurplus_NewestRecordWithoutBEEFKeepsTheOlderLiveAdvert(t *testing.T) {
	f := newSurplusFixture(t)
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tick := 0
	setClock(t, func() time.Time { tick++; return base.Add(time.Duration(tick) * time.Second) })
	older := f.mint("tm_alpha", true)
	f.mint("tm_alpha", false) // newest, no BEEF
	surplus, err := f.adv.SurplusAdvertisements(overlay.ProtocolSHIP, hostedAll)
	if err != nil || len(surplus) != 0 {
		t.Fatalf("surplus = %d adverts, %v; want none (the older live advert is the only live one)", len(surplus), err)
	}
	// A third, live and newest, makes the older live one surplus.
	f.mint("tm_alpha", true)
	surplus, err = f.adv.SurplusAdvertisements(overlay.ProtocolSHIP, hostedAll)
	if err != nil || len(surplus) != 1 {
		t.Fatalf("surplus = %d adverts, %v; want the older live one", len(surplus), err)
	}
	if got := subjectOf(t, surplus[0]); got.Txid != older.Txid {
		t.Fatalf("surplus = %s, want the older live advert %s", got.Txid, older.Txid)
	}
}

// Two live adverts with the same record time: exactly one is revoked and one
// kept, and the tie resolves the same way on every pass.
func TestSurplus_SameCreatedAtRevokesExactlyOne(t *testing.T) {
	f := newSurplusFixture(t)
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	setClock(t, func() time.Time { return fixed })
	a := f.mint("tm_alpha", true)
	b := f.mint("tm_alpha", true)
	surplus, err := f.adv.SurplusAdvertisements(overlay.ProtocolSHIP, hostedAll)
	if err != nil || len(surplus) != 1 {
		t.Fatalf("surplus = %d adverts, %v; want exactly 1", len(surplus), err)
	}
	got := subjectOf(t, surplus[0])
	if got.Txid != a.Txid && got.Txid != b.Txid {
		t.Fatalf("surplus %s is neither minted advert", got.Txid)
	}
	again, err := f.adv.SurplusAdvertisements(overlay.ProtocolSHIP, hostedAll)
	if err != nil || len(again) != 1 || subjectOf(t, again[0]).Txid != got.Txid {
		t.Fatalf("second pass = %d, %v; the tie must resolve the same way", len(again), err)
	}
}
