package main

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

// limitedChosenFixture routes creates through the real limitedAdvertiser while
// the recording advertiser stands in for the wallet-backed one.
type limitedChosenFixture struct {
	*chosenRecordingAdvertiser
	limited limitedAdvertiser
}

func (f limitedChosenFixture) CreateAdvertisements(data []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	return f.limited.CreateAdvertisements(data)
}

func newLimitedChosenFixture(state *goodneighbour.State, walletErr error) (limitedChosenFixture, *int) {
	rec := &chosenRecordingAdvertiser{current: map[overlay.Protocol][]*advertiser.Advertisement{}}
	walletCalls := 0
	return limitedChosenFixture{
		chosenRecordingAdvertiser: rec,
		limited: limitedAdvertiser{
			reserve: state.ReserveAdverts, commit: state.CommitAdverts, rollback: state.RollbackAdverts,
			create: func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
				walletCalls++
				return overlay.TaggedBEEF{Beef: []byte("minted")}, walletErr
			},
		},
	}, &walletCalls
}

func TestChosenPathMintPastLimitMakesNoWalletCreate(t *testing.T) {
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)
	adv, walletCalls := newLimitedChosenFixture(state, nil)
	plan := publicationPlan{ship: []string{"tm_a", "tm_b"}}
	gate := newChosenMintGate(state, nil)

	transactions, err := chosenAdvertisementTransactions(adv, plan, gate)
	if err == nil || len(transactions) != 0 || *walletCalls != 0 {
		t.Fatalf("over-limit mint: tx=%d wallet_calls=%d err=%v", len(transactions), *walletCalls, err)
	}
	if !state.AdvertLimitTripped() {
		t.Fatal("limit did not trip")
	}

	// While tripped the chosen path makes no create attempt at all, but a
	// revocation still goes through.
	adv.current[overlay.ProtocolSLAP] = []*advertiser.Advertisement{{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_old"}}
	transactions, err = chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 0 || len(adv.revokeCalls) != 1 || len(transactions) != 1 {
		t.Fatalf("tripped: tx=%d wallet_calls=%d revokes=%d err=%v", len(transactions), *walletCalls, len(adv.revokeCalls), err)
	}
}

func TestChosenPathFailedCreateRollsBackReservation(t *testing.T) {
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 2}, nil)
	adv, walletCalls := newLimitedChosenFixture(state, errors.New("wallet down"))
	plan := publicationPlan{ship: []string{"tm_a", "tm_b"}}

	if _, err := chosenAdvertisementTransactions(adv, plan, newChosenMintGate(state, nil)); err == nil {
		t.Fatal("wallet failure was not reported")
	}
	if *walletCalls != 1 {
		t.Fatalf("wallet calls = %d", *walletCalls)
	}
	if state.AdvertLimitTripped() || !state.ReserveAdverts(2) {
		t.Fatal("failed create did not release its reserved capacity")
	}
}

func TestChosenPathCountsDuplicateOwnAdverts(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	privateKey := duplicateTestKey(t)
	pw := refuseRevokeWallet{wallet.NewTestWallet(t, privateKey)}
	const domain = "https://node.example"
	ship, slap := federation.NewSHIPStorage(db), federation.NewSLAPStorage(db)
	lock, err := admintoken.NewOverlayAdminToken(pw).Lock(context.Background(), overlay.ProtocolSHIP, domain, "tm_alpha")
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(privateKey.PubKey().Compressed())
	for _, satoshis := range []uint64{1, 2} {
		tx := transaction.NewTransaction()
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: satoshis})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		txid := tx.TxID()
		if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_ship", txid, []uint32{0}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
		if err := ship.StoreSHIPRecord(context.Background(), libraryRecordTxid(txid), 0, identity, domain, "tm_alpha"); err != nil {
			t.Fatal(err)
		}
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	raw := federation.NewAdvertiser(pw, domain, ship, slap, store)
	adv := limitChosenAdvertiser(raw, state)
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	dir := t.TempDir()
	raw.Automatic = openAutomaticAdverts(dir, nodepost.Open(dir, 0, nodepost.Dependencies{}), nil, nil, advertFundingProofs{})
	plan := publicationPlan{ship: []string{"tm_alpha"}}
	// The surplus duplicate is revoked each cycle; this wallet refuses to build
	// the revoke, which must be the only error, and the count is taken anyway.
	err = syncChosenAdvertisements(context.Background(), eng, adv, plan, publicationTrackers{}, newChosenMintGate(state, nil))
	if err == nil {
		t.Fatal("the refused revoke was not reported")
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("error %v is not a joined error", err)
	}
	for _, each := range joined.Unwrap() {
		if !errors.Is(each, errRefusedRevoke) || !strings.Contains(each.Error(), "revoke SHIP advertisements") {
			t.Fatalf("unexpected error in the cycle: %v", each)
		}
	}
	if got := state.Snapshot().DuplicateAdverts; got != 1 {
		t.Fatalf("duplicate adverts on the chosen path = %d, want 1", got)
	}
}

var errRefusedRevoke = errors.New("test wallet: revoke refused")

// refuseRevokeWallet is a working wallet that refuses any action spending an
// input, which is how a revoke is built.
type refuseRevokeWallet struct{ wallet.Interface }

func (w refuseRevokeWallet) CreateAction(ctx context.Context, args wallet.CreateActionArgs, o string) (*wallet.CreateActionResult, error) {
	if len(args.Inputs) > 0 {
		return nil, errRefusedRevoke
	}
	return w.Interface.CreateAction(ctx, args, o)
}
