package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type advertSpendFunc func(context.Context, string, string) bool

func (f advertSpendFunc) CheckUnspentEverywhere(ctx context.Context, coin, retry string) bool {
	return f(ctx, coin, retry)
}

func (f advertSpendFunc) CheckUnspentEverywhereDetailed(ctx context.Context, coin, retry string) (bool, spendwatch.StrictRefusal) {
	return advertSpendAnswer(f(ctx, coin, retry)).CheckUnspentEverywhereDetailed(ctx, coin, retry)
}

func TestWalletRefusesAdvertChangeUntilPosterRetires(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	funding.wallet.SetNodePoster(p.Poster)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	now := time.Now()
	gate := newAdvertMintGateAt(dir, mintTestInterval, walletMintSources(funding.wallet), nil, func() time.Time { return now })
	limited := limitedAdvertiser{Advertiser: adv, mint: gate}
	tagged, err := limited.CreateAdvertisements(oneAdvert)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	id := parent.TxID().String()
	key := (automaticAdvertRecord{Names: []string{oneAdvert[0].TopicOrServiceName}}).key()
	if err := p.Process(t.Context()); err != nil || !slices.Equal(walk.ids, []string{id}) {
		t.Fatalf("post parent once: %v, %v", walk.ids, err)
	}
	now = now.Add(2 * mintTestInterval)
	funding.mine(t, parent)
	mined, err := parent.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := funding.proofs.StoreBEEF(mined); err != nil {
		t.Fatal(err)
	}
	other := []*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_other"}}
	if _, err := limited.CreateAdvertisements(other); !errors.Is(err, wallet.ErrAdvertFunding) {
		t.Errorf("second mint before retirement: %v", err)
	}
	if !p.Pending(key) || len(p.submitted) != 1 {
		t.Fatalf("parent hold or submission count changed: pending %v, submissions %v", p.Pending(key), p.submitted)
	}

	// Explicit funding may name change even when the toolbox allocator has
	// not promoted the output yet. Supply the already-mined parent BEEF.
	candidate := nodepost.Candidate{TxID: id, Reference: p.reference, Signed: tagged.Beef, Funding: []string{funding.coin}}
	candidate.Change, err = funding.wallet.SnapshotChange(t.Context(), candidate)
	if err != nil || len(candidate.Change) == 0 {
		t.Fatalf("find parked change: %v, %v", candidate.Change, err)
	}
	args := sdk.CreateActionArgs{
		Description: "Attempt to spend mint change",
		InputBEEF:   mined,
		Inputs: []sdk.CreateActionInput{{
			Outpoint:         transaction.Outpoint{Txid: *parent.TxID(), Index: candidate.Change[0].Index},
			InputDescription: "Mint change", UnlockingScriptLength: 108,
		}},
	}
	if _, err := funding.wallet.Wallet().CreateAction(t.Context(), args, "anvil"); err == nil || !strings.Contains(err.Error(), "wallet_advert_output_held") {
		t.Fatalf("explicit wallet input did not refuse held change: %v", err)
	}
	// The proof can reach the wallet before the poster runs. Its allocator
	// now has mined change rows, while the journal still holds the parent.
	if err := funding.wallet.MergeMined(t.Context(), candidate, mined, func(ctx context.Context) func() {
		return funding.headers.PinRootAtDepth(ctx, parent.TxID(), parent.MerklePath.BlockHeight, 1)
	}); err != nil {
		t.Fatalf("apply wallet proof before the poster retires the parent: %v", err)
	}
	noSend := true
	if _, err := funding.wallet.Wallet().CreateAction(t.Context(), sdk.CreateActionArgs{
		Description: "Try automatic funding from held change",
		Outputs: []sdk.CreateActionOutput{{
			Satoshis: 1, LockingScript: *parent.Outputs[0].LockingScript, OutputDescription: "Test output",
		}},
		Options: &sdk.CreateActionOptions{NoSend: &noSend},
	}, "anvil"); err == nil {
		t.Fatal("wallet allocator selected the held parent's mined change")
	}
	if err := p.Process(t.Context()); err != nil || !slices.Equal(walk.ids, []string{id}) {
		t.Fatalf("parent did not settle normally: %v, %v, posts %v", err, p.DoctorUnknownTip(), walk.ids)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || entries[0].Stage != nodepost.StageSettled || entries[0].Outcome != id ||
		len(p.DoctorUnknownTip()) != 0 {
		t.Fatalf("expected the mined parent to be retired by the wallet and held only for local admission: %v", err)
	}
	if _, err := adv.CreateAdvertisements(other); err != nil {
		t.Fatalf("proof-merged change was unavailable while the parent awaited admission: %v", err)
	}
	overlayFixture := newAdvertAdminFixture(t)
	if err := automaticAdvertActions(adv).retryDelivery(t.Context(), overlayFixture.eng, gate, newFederationTestLogger()); err != nil || p.Pending(key) {
		t.Fatalf("settled parent did not leave the journal after admission: %v", err)
	}
}

func TestWalletSendWithRefusesSignedAdvertBeforeSubmit(t *testing.T) {
	t.Run("mint", func(t *testing.T) { testWalletSendWithBeforeSubmit(t, false) })
	t.Run("automatic-withdrawal", func(t *testing.T) { testWalletSendWithBeforeSubmit(t, true) })
}

func testWalletSendWithBeforeSubmit(t *testing.T, withdraw bool) {
	t.Helper()
	arc := &advertARC{}
	client := arc.client(t)
	funding := openFundedAdvertWallet(t, 50_000, client, true)
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	build := func() { _, _ = adv.CreateAdvertisements(oneAdvert) }
	interruptAt := 2
	if withdraw {
		mintActions := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
		adv.Automatic = mintActions
		tagged, err := adv.CreateAdvertisements(oneAdvert)
		if err != nil {
			t.Fatal(err)
		}
		parent, err := transaction.NewTransactionFromBEEF(tagged.Beef)
		if err != nil {
			t.Fatal(err)
		}
		funding.mine(t, parent)
		beef, err := parent.AtomicBEEF(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := funding.proofs.StoreBEEF(beef); err != nil {
			t.Fatal(err)
		}
		if err := p.Process(t.Context()); err != nil || len(p.DoctorUnknownTip()) != 0 {
			t.Fatalf("retire the withdrawal's parent: %v, %v", err, p.DoctorUnknownTip())
		}
		// Start the next publication with the mined advert already delivered.
		if err := p.RetryDelivery(t.Context(), time.Now(), publication.Expiry, nodepost.Delivery{Admit: func(context.Context, nodepost.Entry, nodepost.Candidate) error { return nil }}); err != nil {
			t.Fatal(err)
		}
		p.submitted = nil
		build = func() {
			_, _ = adv.RevokeAdvertisements([]*advertiser.Advertisement{{
				Protocol: overlay.ProtocolSHIP, TopicOrService: oneAdvert[0].TopicOrServiceName, Beef: beef, OutputIndex: 0,
			}})
		}
		interruptAt = 1
	}
	checks := 0
	const interrupted = "interrupted before Submit"
	verify.spends = advertSpendFunc(func(context.Context, string, string) bool {
		checks++
		if checks == interruptAt {
			panic(interrupted)
		}
		return true
	})
	actions := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	adv.Automatic = actions
	func() {
		defer func() {
			if got := recover(); got != interrupted {
				t.Fatalf("did not stop after signing: %v", got)
			}
		}()
		build()
	}()
	funding.wallet.Close()
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), client, newFederationTestLogger())
	reopened, err := wallet.New(funding.key.Wif(), funding.dir, funding.headers, funding.proofs, broadcaster, client, newFederationTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	reopened.SetNodePoster(p.Poster)
	actions = openAutomaticAdverts(dir, p, reopened, funding.key, verify)
	key := (automaticAdvertRecord{Names: []string{oneAdvert[0].TopicOrServiceName}}).key()
	candidate, state, err := reopened.ReadAutomaticAdvert(t.Context(), automaticTestIntent(t, actions, key).Reference)
	if err != nil || state != wdk.TxStatusNoSend || candidate.TxID == "" || len(p.DoctorUnknownTip()) != 0 {
		t.Fatalf("expected signed wallet action and empty journal: state %q, txid %q, error %v", state, candidate.TxID, err)
	}
	mux := http.NewServeMux()
	reopened.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	initial := len(arc.posted())
	for _, route := range []string{"/wallet/create-action", "/wallet/sign-action"} {
		body := fmt.Sprintf(`{"description":"Post parked action","options":{"sendWith":[%q],"acceptDelayedBroadcast":false}}`, candidate.TxID)
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		code := "wallet_send_with_held"
		if route == "/wallet/create-action" {
			code = "wallet_advert_output_held"
		}
		if res.Code != http.StatusConflict || res.Body.String() != fmt.Sprintf("{\"error\":%q}\n", code) {
			t.Errorf("%s = %d %s", route, res.Code, res.Body.String())
		}
	}
	tx, err := transaction.NewTransactionFromBEEF(candidate.Signed)
	if err != nil {
		t.Fatal(err)
	}
	change, err := reopened.SnapshotChange(t.Context(), candidate)
	if err != nil || len(change) == 0 {
		t.Fatalf("signed action has no change: %v", err)
	}
	explicit := fmt.Sprintf("%s.%d", candidate.TxID, change[0].Index)
	noSendChange := fmt.Sprintf("%s.%d", candidate.TxID, change[len(change)-1].Index)
	inputBEEF, err := json.Marshal(append([]byte(nil), candidate.Signed...))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		fmt.Sprintf(`{"description":"Spend parked change","labels":["fixture-child"],"inputBEEF":%s,"inputs":[{"outpoint":%q,"unlockingScriptLength":108,"inputDescription":"Spend change"}],"outputs":[{"lockingScript":"51","satoshis":1,"outputDescription":"Test output"}],"options":{"noSend":true}}`, inputBEEF, explicit),
		fmt.Sprintf(`{"description":"Spend parked change","labels":["fixture-child"],"outputs":[{"lockingScript":"51","satoshis":1,"outputDescription":"Test output"}],"options":{"noSend":true,"noSendChange":[%q]}}`, noSendChange),
	} {
		req := httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(body))
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusConflict || res.Body.String() != "{\"error\":\"wallet_advert_output_held\"}\n" {
			t.Errorf("create-action spending %s returned %d without the fixed guard code", tx.TxID(), res.Code)
		}
	}
	actionsList, err := reopened.Wallet().ListActions(t.Context(), sdk.ListActionsArgs{Labels: []string{"fixture-child"}}, "")
	if err != nil || actionsList == nil || len(actionsList.Actions) != 0 {
		t.Fatalf("refused create-action wrote a wallet action: %v", err)
	}
	if len(arc.posted()) != initial || len(p.submitted) != 0 || len(walk.ids) != 0 {
		t.Fatalf("pre-Submit posting: wallet %v, submissions %v, module posts %v", arc.posted()[initial:], p.submitted, walk.ids)
	}
}
