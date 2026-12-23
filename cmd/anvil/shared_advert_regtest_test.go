package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestSharedAdvertJournalRegtest(t *testing.T) {
	rpc := requireAdvertRegtest(t)
	t.Run("mint-admit-expire-one-tracker-no-second-mint", func(t *testing.T) {
		f := newAdvertAdminFixture(t)
		nw, chain, walk, posts, _ := openAdvertRegtestWallet(t, f, rpc)
		f.adv.Wallet, f.eng.ChainTracker = nw.Wallet(), chain
		verified := advertFundingProofs{headers: chain, proofs: rpc, spends: advertSpendAnswer(true)}
		p := nodepost.Open(f.ops.DataDir, 2, nodepost.Dependencies{
			Wallet: nw, Headers: chain, Proofs: rpc,
			Broadcaster: anvilwallet.AdvertBroadcaster{Broadcaster: walk, Verify: verified.verify, Wallet: nw},
		})
		nw.SetNodePoster(p)
		actions := openAutomaticAdverts(f.ops.DataDir, p, nw, f.key, verified)
		f.adv.Automatic = actions
		trackers := publicationTrackers{ship: []string{"https://tracker.invalid"}}
		netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "127.0.0.1" && req.URL.Path == "/v1/tx" {
				return http.DefaultTransport.RoundTrip(req)
			}
			if req.URL.Host != "tracker.invalid" {
				return nil, errors.New("unexpected tracker")
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("offline"))}, nil
		}))
		plan := publicationPlan{ship: []string{"tm_example"}}
		sync := func() error {
			return syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers)
		}
		if err := sync(); err == nil {
			t.Fatal("failing tracker did not leave a pending delivery")
		}
		entries, err := p.Entries()
		if err != nil || len(entries) != 1 || !entries[0].LocalAdmitted || entries[0].Kind != nodepost.Mint {
			t.Fatalf("expected a durable admitted mint: %v", err)
		}
		id := entries[0].Original.TxID
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		rpc.must(t, "getmempoolentry", id)
		rpc.mine(t, 1, regtestAdvertMiner(t))
		rpc.seedHeaders(t, chain)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		entries, err = p.Entries()
		if err != nil || len(entries) != 1 || entries[0].Stage != nodepost.StageSettled {
			t.Fatalf("expected settled mint awaiting delivery: %v", err)
		}
		now := entries[0].FirstSeen.Add(publication.Expiry + time.Second)
		actions.now = func() time.Time { return now }
		for range 2 {
			if err := sync(); err != nil {
				t.Fatal(err)
			}
		}
		if nodepost.HasPostingState(f.ops.DataDir) || len(posts.posted()) != 1 {
			t.Fatal("sender attempted a second mint after tracker expiry")
		}
		assertNoLegacyAdvertFiles(t, f.ops.DataDir)
	})
	t.Run("manual-withdraw-to-removal-through-startup-wiring", func(t *testing.T) {
		f := newAdvertAdminFixture(t)
		nw, chain, walk, posts, _ := openAdvertRegtestWallet(t, f, rpc)
		w := nw.Wallet()
		f.eng.ChainTracker, f.adv.Wallet = chain, w
		f.eng.Broadcaster = &advertAcceptingBroadcaster{}
		verified := advertFundingProofs{headers: chain, proofs: rpc, spends: advertSpendAnswer(true)}
		p := nodepost.Open(f.ops.DataDir, 2, nodepost.Dependencies{
			Wallet: nw, Headers: chain, Proofs: rpc,
			Broadcaster: anvilwallet.AdvertBroadcaster{Broadcaster: walk, Verify: verified.verify, Wallet: nw},
		})
		nw.SetNodePoster(p)
		cfg := &config.Config{}
		cfg.Node.DataDir, cfg.Node.PublicURL = f.ops.DataDir, f.adv.HostingURL
		rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng, shipStore: f.seed.ship,
			slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: p}
		netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "127.0.0.1" && req.URL.Path == "/v1/tx" {
				return http.DefaultTransport.RoundTrip(req)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(req)))}, nil
		}))
		actions := openAutomaticAdverts(f.ops.DataDir, p, nw, f.key, verified)
		f.adv.Automatic = actions
		plan := publicationPlan{ship: []string{"tm_regtest"}}
		if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, publicationTrackers{}); err != nil {
			t.Fatal(err)
		}
		mints := automaticTestEntries(t, actions)
		if len(mints) != 1 || mints[0].Kind != nodepost.Mint || !mints[0].LocalAdmitted {
			t.Fatal("expected one journaled mint")
		}
		mintID := mints[0].Original.TxID
		assertNoLegacyAdvertFiles(t, f.ops.DataDir)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		rpc.must(t, "getmempoolentry", mintID)
		rpc.mine(t, 1, regtestAdvertMiner(t))
		rpc.seedHeaders(t, chain)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, publicationTrackers{}); err != nil || p.Pending(mints[0].Key) {
			t.Fatalf("mint did not settle and leave the journal: %v", err)
		}
		mintHash, err := chainhash.NewHashFromHex(mintID)
		if err != nil {
			t.Fatal(err)
		}
		ship := transaction.Outpoint{Txid: *mintHash}
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
		rt.wireAdminAdvertisements(w, func(ctx context.Context, ref []byte, id *chainhash.Hash) api.AdvertActionState {
			return api.AdvertActionState(nw.AdvertWithdrawalState(ctx, ref, id, federation.ManualRevocationLabel))
		}, func(ctx context.Context, ref []byte) ([]byte, *chainhash.Hash) {
			return nw.AdvertWithdrawalSigned(ctx, ref, federation.ManualRevocationLabel)
		})
		t.Cleanup(rt.close)
		f.server = f.newServer(t, rt.advertOps, false)
		// Pending, and published nowhere, until it settles.
		response := f.postOutpoint(t, ship)
		pendingAdvertID(t, response.Code, response.Body.Bytes())
		entries, err := p.Entries()
		if err != nil || len(entries) != 1 || entries[0].Kind != nodepost.ManualWithdrawal || entries[0].LocalAdmitted {
			t.Fatalf("manual withdrawal absent from the shared journal: %v", err)
		}
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
		assertNoLegacyAdvertFiles(t, cfg.Node.DataDir)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		id := entries[0].Original.TxID
		rpc.must(t, "getmempoolentry", id)
		rpc.mine(t, 1, regtestAdvertMiner(t))
		rpc.seedHeaders(t, chain)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := rt.advertOps.RetryDelivery(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		if nodepost.HasPostingState(cfg.Node.DataDir) || !slices.Equal(posts.posted(), []string{mintID, id}) {
			t.Fatal("settled withdrawal did not leave the journal")
		}
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`)
		assertNoLegacyAdvertFiles(t, cfg.Node.DataDir)
	})
}
