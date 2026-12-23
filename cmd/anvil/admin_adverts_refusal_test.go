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
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type advertAcceptingBroadcaster struct {
	transactions []*transaction.Transaction
}

func (b *advertAcceptingBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	b.transactions = append(b.transactions, tx)
	return &transaction.BroadcastSuccess{Txid: tx.TxID().String()}, nil
}

func (b *advertAcceptingBroadcaster) BroadcastCtx(_ context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.Broadcast(tx)
}

// Make the real-wallet mint synchronous and keep the advert at vout 0.
type advertSynchronousMintWallet struct{ wallet.Interface }

func (w advertSynchronousMintWallet) CreateAction(ctx context.Context, args wallet.CreateActionArgs, originator string) (*wallet.CreateActionResult, error) {
	if len(args.Outputs) > 0 && len(args.Inputs) == 0 {
		no := false
		args.Options = &wallet.CreateActionOptions{AcceptDelayedBroadcast: &no, RandomizeOutputs: &no}
	}
	return w.Interface.CreateAction(ctx, args, originator)
}

type advertARC struct {
	mu     sync.Mutex
	refuse bool
	posts  []string
}

func (a *advertARC) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method != "POST" || r.URL.Path != "/v1/tx" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	txid := tx.TxID().String()
	a.posts = append(a.posts, txid)
	if a.refuse {
		w.WriteHeader(465)
		return
	}
	_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
}

func (a *advertARC) client(t *testing.T) *txrelay.ARCClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(server.Close)
	return txrelay.NewARCClient(server.URL, "")
}

func (a *advertARC) setRefuse(refuse bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = refuse
}

func (a *advertARC) posted() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.posts)
}

func TestAdvertRevokePendingSelectionDoesNotBlockDisjointWithdrawal(t *testing.T) {
	f := newAdvertAdminFixture(t)
	first := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_first")
	second := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_second")
	var outage, accepting advertARC
	firstEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outage.serve(httptest.NewRecorder(), r)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(firstEndpoint.Close)
	secondEndpoint := httptest.NewServer(http.HandlerFunc(accepting.serve))
	t.Cleanup(secondEndpoint.Close)
	client := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{
		{Kind: txrelay.BroadcasterARC, URL: firstEndpoint.URL},
		{Kind: txrelay.BroadcasterARC, URL: secondEndpoint.URL},
	})
	walk := txrelay.NewBroadcaster(txrelay.NewMempool(), client, newFederationTestLogger())
	n := advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}, post: walk.BroadcastBEEFThroughWalk}
	deps := nodepost.Dependencies{Headers: n, Wallet: n, Broadcaster: n, Proofs: n}
	f.wirePosting(t, nodepost.Open(f.ops.DataDir, 2, deps), newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL))

	var admissions []string
	submit := f.ops.Submit
	f.ops.Submit = func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		admissions = append(admissions, advertTestTaggedID(t, tagged))
		return submit(ctx, tagged)
	}
	failDelivery := true
	f.ops.Trackers = map[string][]string{"tm_ship": {"https://tracker.invalid"}}
	f.ops.Deliver = func(_ context.Context, tagged overlay.TaggedBEEF, _ string) error {
		if failDelivery && advertTestTaggedID(t, tagged) == admissions[0] {
			return errors.New("first tracker delivery interrupted")
		}
		return nil
	}
	response := f.postOutpoint(t, first)
	firstID := pendingAdvertID(t, response.Code, response.Body.Bytes())
	// Not settled yet, so not admitted locally.
	f.lookup(t, "ls_ship", `{"topics":["tm_first"]}`, first)
	response = f.postOutpoint(t, second)
	secondID := pendingAdvertID(t, response.Code, response.Body.Bytes())
	if secondID == firstID {
		t.Fatalf("disjoint selection returned %d %s", response.Code, response.Body)
	}
	want := []string{firstID, secondID}
	if len(outage.posted()) != 0 || len(accepting.posted()) != 0 {
		t.Fatal("request posted before the shared module processed its saved entries")
	}
	reopened := nodepost.Open(f.ops.DataDir, 2, deps)
	if err := reopened.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if first, second := outage.posted(), accepting.posted(); !slices.Equal(first, []string{firstID}) ||
		!slices.Equal(slices.Sorted(slices.Values(second)), want) {
		t.Fatalf("walk did not recover from HTTP 500: first endpoint %v (want %s), second %v (want %v)", first, firstID, second, want)
	}
	// Once settled, both publish; the first one's tracker delivery is interrupted.
	settleAdvertEntries(t, f.ops.DataDir)
	if err := f.ops.RetryDelivery(t.Context(), ""); err == nil {
		t.Fatal("the interrupted tracker delivery was not reported")
	}
	assertAdvertDone(t, f.ops.DataDir, secondID)
	f.lookup(t, "ls_ship", `{"topics":["tm_second"]}`)
	failDelivery = false
	rt := f.adminRuntime(t, reopened, newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL))
	// Keep the fixture tracker transport through the restart.
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "tracker.invalid" {
			return http.DefaultTransport.RoundTrip(r)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(r)))}, nil
	}))
	rt.cfg.Overlay.SHIPTrackers = f.ops.Trackers["tm_ship"]
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.actionState, nil)
	if err := rt.advertOps.RecoverRevocation(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertAdvertDone(t, f.ops.DataDir, firstID)
	f.lookup(t, "ls_ship", `{"topics":["tm_first"]}`)
	if !slices.Equal(slices.Sorted(slices.Values(admissions)), want) || f.wallet.createCalls != 2 || f.wallet.signCalls != 2 || f.wallet.abortCalls != 0 || f.wallet.sendCalls != 0 {
		t.Fatalf("admissions %v, wallet create/sign/abort/send %d/%d/%d/%d", admissions,
			f.wallet.createCalls, f.wallet.signCalls, f.wallet.abortCalls, f.wallet.sendCalls)
	}
}

func advertTestTaggedID(t *testing.T, tagged overlay.TaggedBEEF) string {
	t.Helper()
	_, _, id, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || id == nil {
		t.Fatalf("withdrawal subject missing: %v", err)
	}
	return id.String()
}
