package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type advertSpendAnswer bool

func (a advertSpendAnswer) CheckUnspentEverywhere(context.Context, string, string) bool {
	return bool(a)
}

func (a advertSpendAnswer) CheckUnspentEverywhereDetailed(context.Context, string, string) (bool, spendwatch.StrictRefusal) {
	if a {
		return true, spendwatch.StrictRefusal{}
	}
	return false, spendwatch.StrictRefusal{Reason: spendwatch.StatusSpent}
}

type advertProofFunc func(context.Context, string) ([]byte, string, error)

func (f advertProofFunc) FetchBEEFQuiet(ctx context.Context, id string) ([]byte, string, error) {
	return f(ctx, id)
}

type advertModuleWalk struct {
	ids   []string
	beefs [][]byte
}

func (b *advertModuleWalk) BroadcastBEEFThroughWalk(_ context.Context, beef []byte) (*txrelay.BroadcastResult, error) {
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return nil, err
	}
	b.ids = append(b.ids, tx.TxID().String())
	b.beefs = append(b.beefs, beef)
	return &txrelay.BroadcastResult{TxID: tx.TxID().String(), Accepted: true}, nil
}

type observedAdvertPoster struct {
	*nodepost.Poster
	t         *testing.T
	wallet    *wallet.NodeWallet
	submitted []string
	reference string
	refuse    error
	heldCoin  string
}

func (p *observedAdvertPoster) Submit(ctx context.Context, key string, beef []byte, ref string, inputs []string) (string, error) {
	p.t.Helper()
	p.reference = ref
	c, state, err := p.wallet.ReadAutomaticAdvert(ctx, ref)
	if err != nil || state != wdk.TxStatusNoSend || c.TxID == "" {
		p.t.Fatalf("module received a wallet action in state %q, error %v", state, err)
	}
	if p.refuse != nil {
		return "", p.refuse
	}
	id, err := p.Poster.Submit(ctx, key, beef, ref, inputs)
	if err == nil {
		p.submitted = append(p.submitted, id)
	}
	return id, err
}

func (p *observedAdvertPoster) DoctorUnknownTip() []doctor.Result {
	if p.heldCoin != "" {
		return []doctor.Result{{Fields: map[string]any{"topic": "tm_another", "coin": p.heldCoin}}}
	}
	return p.Poster.DoctorUnknownTip()
}

func newAdvertPosterFixture(t *testing.T, dir string, funding fundedAdvertWallet) (*observedAdvertPoster, advertFundingProofs, *advertModuleWalk) {
	t.Helper()
	proofs := nodePostProofs{local: funding.proofs, headers: funding.headers}
	verify := advertFundingProofs{headers: funding.headers, proofs: proofs, spends: advertSpendAnswer(true)}
	walk := &advertModuleWalk{}
	p := nodepost.Open(dir, 2, nodepost.Dependencies{Headers: funding.headers, Proofs: proofs,
		Wallet: funding.wallet, Broadcaster: wallet.AdvertBroadcaster{Broadcaster: walk, Verify: verify.verify, Wallet: funding.wallet}})
	return &observedAdvertPoster{Poster: p, t: t, wallet: funding.wallet}, verify, walk
}

func TestEngineAdvertMintUsesNodePost(t *testing.T) {
	f := newAdvertAdminFixture(t)
	arc := &advertARC{}
	funding := openFundedAdvertWallet(t, 50_000, arc.client(t), true)
	p, verify, walk := newAdvertPosterFixture(t, f.ops.DataDir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, f.seed.ship, f.seed.slap, f.seed.store)
	actions := openAutomaticAdverts(f.ops.DataDir, p, funding.wallet, funding.key, verify)
	adv.Automatic = actions
	f.eng.Advertiser, f.eng.HostingURL = adv, advertNewDomain
	mempool := txrelay.NewMempool()
	sdkBroadcaster := txrelay.NewSDKBroadcaster(txrelay.NewBroadcaster(mempool, nil, newFederationTestLogger()))
	sdkBroadcaster.SetJournaled(actions.journaled)
	f.eng.Broadcaster = sdkBroadcaster
	var admissions []string
	observeDurableAdvertAdmission(t, f, &admissions)
	deliveries := make(chan string, 4)
	var lookups atomic.Int32
	var answers []*lookup.OutputListItem
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/lookup":
			var q lookup.LookupQuestion
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Service != "ls_slap" {
				http.Error(w, "unexpected lookup question", http.StatusBadRequest)
				return
			}
			lookups.Add(1)
			_ = json.NewEncoder(w).Encode(lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: answers})
		case r.Method == http.MethodPost && r.URL.Path == "/submit":
			raw, err := io.ReadAll(r.Body)
			_, _, id, parseErr := transaction.ParseBeef(raw)
			if err != nil || parseErr != nil || id == nil || r.Header.Get("X-Topics") != `["tm_ship","tm_slap"]` {
				http.Error(w, "unexpected submission", http.StatusBadRequest)
				return
			}
			entries := automaticTestEntries(t, actions)
			if len(entries) != 1 || !entries[0].LocalAdmitted || entries[0].Original.TxID != id.String() {
				t.Error("tracker delivery preceded the local admission checkpoint")
			}
			deliveries <- id.String()
			_, _ = io.WriteString(w, trackerSteakFor(raw, r.Header.Get("X-Topics")))
		default:
			http.NotFound(w, r)
		}
	}))
	peerURL := "http://" + peer.Listener.Addr().String()
	answers = []*lookup.OutputListItem{syncTestAdvert(t, newFederationTestWallet(t), overlay.ProtocolSLAP, peerURL, "ls_ship")}
	peer.Start()
	t.Cleanup(peer.Close)
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{SLAPTrackers: []string{peer.URL}, NetworkPreset: overlay.NetworkMainnet})
	hosts, err := resolver.FindCompetentHosts(t.Context(), "ls_ship")
	if err != nil || !slices.Equal(hosts, []string{peer.URL}) || lookups.Load() == 0 {
		t.Fatalf("loopback tracker discovery returned %v: %v", hosts, err)
	}
	actions.trackers = publicationTrackers{ship: hosts, slap: hosts}
	netguard.SetRoundTripperForTest(t, http.DefaultTransport)
	before := len(arc.posted())
	if err := syncAdvertisementsOnce(t.Context(), f.eng, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	var received []string
	for len(deliveries) > 0 {
		received = append(received, <-deliveries)
	}
	if len(p.submitted) != 1 || !slices.Equal(admissions, p.submitted) || !slices.Equal(received, p.submitted) {
		t.Fatalf("module submissions %v, local admission %v, tracker delivery %v", p.submitted, admissions, received)
	}
	if mempool.Count() != 0 {
		t.Fatal("the engine broadcaster bypassed the posting module")
	}
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(walk.ids, p.submitted) || len(arc.posted()) != before {
		t.Fatalf("module posts %v, wallet ARC posts %v", walk.ids, arc.posted()[before:])
	}
}

type advertAbortOnce struct {
	*wallet.NodeWallet
	tries int
}

func (w *advertAbortOnce) AbortUnsharedAdvert(ctx context.Context, ref string) error {
	w.tries++
	if w.tries == 1 {
		return errors.New("abort unavailable")
	}
	return w.NodeWallet.AbortUnsharedAdvert(ctx, ref)
}

func TestNeverWrittenAdvertRetriesWalletAbort(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	dir := t.TempDir()
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	p.refuse = nodepost.ErrNotWritten
	w := &advertAbortOnce{NodeWallet: funding.wallet}
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	actions := openAutomaticAdverts(dir, p, w, funding.key, verify)
	adv.Automatic = actions
	if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, nodepost.ErrNotWritten) || w.tries != 1 {
		t.Fatalf("journal refusal error %v, abort calls %d", err, w.tries)
	}
	if _, state, err := w.ReadAutomaticAdvert(t.Context(), p.reference); err != nil || state != wdk.TxStatusNoSend || len(automaticTestEntries(t, actions)) != 1 {
		t.Fatalf("unconfirmed abort lost its reference: wallet state %q, error %v", state, err)
	}
	actions = openAutomaticAdverts(dir, p, w, funding.key, verify)
	delivery := nodepost.Delivery{Admit: func(context.Context, nodepost.Entry, nodepost.Candidate) error {
		t.Fatal("aborted transaction reached delivery")
		return nil
	}}
	if err := errors.Join(actions.recoverIntents(t.Context()), p.RetryDelivery(t.Context(), actions.now(), time.Hour, delivery)); err != nil {
		t.Fatal(err)
	}
	if _, state, err := w.ReadAutomaticAdvert(t.Context(), p.reference); err != nil || state != wdk.TxStatusAborted || len(automaticTestEntries(t, actions)) != 0 || w.tries != 2 {
		t.Fatalf("wallet did not confirm the retry: wallet state %q, calls %d, error %v", state, w.tries, err)
	}
}

func TestNeverWrittenAdvertConfirmsWalletAbort(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	p.refuse = nodepost.ErrNotWritten
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	actions := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	adv.Automatic = actions
	if tagged, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, nodepost.ErrNotWritten) || len(tagged.Beef) != 0 {
		t.Fatalf("journal refusal returned %d bytes and error %v", len(tagged.Beef), err)
	}
	if _, state, err := funding.wallet.ReadAutomaticAdvert(t.Context(), p.reference); err != nil || state != wdk.TxStatusAborted {
		t.Fatalf("wallet did not confirm the abort: state %q, error %v", state, err)
	}
	if len(automaticTestEntries(t, actions)) != 0 || len(p.DoctorUnknownTip()) != 0 || len(walk.ids) != 0 {
		t.Fatal("the refused transaction was still reserved, journaled, or posted")
	}
}

func TestAutomaticMintRefusesUnverifiedFunding(t *testing.T) {
	for _, mode := range []string{"unmined", "wrong header", "unknown spend", "reserved", "pending input"} {
		t.Run(mode, func(t *testing.T) {
			funding := openFundedAdvertWallet(t, 50_000, nil, mode != "unmined")
			dir := t.TempDir()
			p, verify, _ := newAdvertPosterFixture(t, dir, funding)
			switch mode {
			case "wrong header":
				id, _, _ := strings.Cut(funding.coin, ".")
				beef, err := funding.proofs.GetBEEF(id)
				if err != nil {
					t.Fatal(err)
				}
				tx, err := transaction.NewTransactionFromBEEF(beef)
				if err != nil {
					t.Fatal(err)
				}
				tx.MerklePath.BlockHeight = 1
				beef, err = tx.AtomicBEEF(false)
				if err != nil {
					t.Fatal(err)
				}
				verify.proofs = advertProofFunc(func(context.Context, string) ([]byte, string, error) { return beef, "fixture", nil })
			case "unknown spend":
				verify.spends = advertSpendAnswer(false)
			case "reserved":
				noSend, sign := true, false
				res, err := funding.wallet.Wallet().CreateAction(t.Context(), sdk.CreateActionArgs{
					Description: "Reserve the funding coin",
					Options:     &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &sign},
					Outputs:     []sdk.CreateActionOutput{{Satoshis: 1, LockingScript: script.Script{script.OpFALSE, script.OpRETURN}, OutputDescription: "Reservation"}},
				}, "anvil")
				if err != nil || res.SignableTransaction == nil {
					t.Fatalf("reserve coin: %v", err)
				}
			case "pending input":
				p.heldCoin = funding.coin
			}
			adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
			adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
			gate := newAdvertMintGate(dir, mintTestInterval, walletMintSources(funding.wallet), nil)
			limited := limitedAdvertiser{Advertiser: adv, mint: gate}
			if _, err := limited.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFunding) || p.reference != "" {
				t.Fatalf("funding refusal = %v, wallet reached module %t", err, p.reference != "")
			}
			want := doctor.AdvertFundingReason
			if mode == "unmined" {
				want = doctor.AdvertFundingUnconfirmedReason
			}
			if reason, _, _, unavailable := gate.doctorState(); !unavailable || reason != want {
				t.Fatalf("doctor reason = %q, unavailable = %v", reason, unavailable)
			}
		})
	}
}
