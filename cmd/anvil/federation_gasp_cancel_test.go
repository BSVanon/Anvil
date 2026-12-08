package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// fanInServer serves the fixture's GASP remote over real HTTP. Dependencies
// other than the root's first (in txid order) wait delay before answering, so
// the first one's reply goes over the byte budget while the rest are in
// flight. onDependency runs for each dependency request.
func fanInServer(t *testing.T, f *travFixture, big transaction.Outpoint, delay time.Duration, onDependency func()) (*httptest.Server, transaction.Outpoint) {
	t.Helper()
	rootTx, err := transaction.NewTransactionFromHex(f.remote.nodes[big].RawTx)
	if err != nil {
		t.Fatal(err)
	}
	deps := make([]transaction.Outpoint, 0, len(rootTx.Inputs))
	for _, in := range rootTx.Inputs {
		deps = append(deps, transaction.Outpoint{Txid: *in.SourceTXID, Index: in.SourceTxOutIndex})
	}
	sort.Slice(deps, func(i, j int) bool { return bytes.Compare(deps[i].Txid[:], deps[j].Txid[:]) < 0 })
	fast := deps[0]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/requestSyncResponse":
			_ = json.NewEncoder(w).Encode(&gasp.InitialResponse{UTXOList: f.remote.roots, Since: 0})
		case "/requestForeignGASPNode":
			var req gasp.NodeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			op := transaction.Outpoint{Txid: *req.Txid, Index: req.OutputIndex}
			node, err := f.remote.RequestNode(r.Context(), req.GraphID, &op, req.Metadata)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if op != big {
				if onDependency != nil {
					onDependency()
				}
				if op != fast {
					select {
					case <-time.After(delay):
					case <-r.Context().Done():
						return
					}
				}
			}
			_ = json.NewEncoder(w).Encode(node)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, fast
}

// gaspTestChain builds the production remote chain over a real HTTP remote:
// the standard peer chain, or the member route's chain, which adds the oversize
// remote beneath the same failure recorder.
func gaspTestChain(srv *httptest.Server, member bool) (*gaspNodeCacheRemote, *unavailableSkippingRemote) {
	var base gasp.Remote = engine.NewOverlayGASPRemote(srv.URL, "tm_test", srv.Client(), 8)
	if member {
		base = newOversizeSkippingRemote(base, "peer", "tm_test", gaspstatus.New(0))
	}
	unavailable := newUnavailableSkippingRemote(base, "peer", "tm_test", gaspstatus.New(0))
	return newGASPNodeCacheRemote(unavailable), unavailable
}

// A root over the byte budget while its other dependency fetches are in flight
// over a real HTTP client: the fetches the budget cancels are not the peer's
// failures. The item is skipped, the page completes, the cursor moves and
// nothing is held for a backoff, with no latency and with slow siblings, on
// the standard chain and on the member route's chain.
func TestGASPByteLimitOverHTTPSkipsTheItemWithoutAPeerFailure(t *testing.T) {
	for _, member := range []bool{false, true} {
		for _, delay := range []time.Duration{0, 300 * time.Millisecond} {
			for run := 0; run < 3; run++ {
				f := newTravFixture(t, 0)
				big := addFanInRoot(t, f, 8, 50)
				srv, _ := fanInServer(t, f, big, delay, nil)
				chain, unavailable := gaspTestChain(srv, member)
				provider := gasp.NewGASP(gasp.Params{Storage: f.storage, Remote: chain, Unidirectional: true, Concurrency: 1, Topic: "tm_test"})
				ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{nodes: 4096, bytes: gaspNodeSize(f.remote.nodes[big]) + 1})
				skips := &gaspSkipRecord{}
				err := syncGASPPage(ctx, provider, 1, slog.Default(), "[test]", skips)
				provider.Close()
				label := map[bool]string{false: "standard", true: "member"}[member]
				if err != nil {
					t.Fatalf("%s chain, %v latency, run %d: the page failed: %v", label, delay, run, err)
				}
				if skips.total != 1 || skips.items[0].outpoint != big {
					t.Fatalf("%s chain, %v latency, run %d: skips = %+v, want exactly the fan-in root", label, delay, run, skips.items)
				}
				if held := unavailable.TakePeerFailure(); held != nil {
					t.Fatalf("%s chain, %v latency, run %d: a peer failure was recorded: %v", label, delay, run, held)
				}
				if provider.LastInteraction != 50 {
					t.Fatalf("%s chain, %v latency, run %d: the cursor is at %v, want 50", label, delay, run, provider.LastInteraction)
				}
				if f.storage.finalized[big] {
					t.Fatalf("%s chain: the over-budget root was finalized", label)
				}
			}
		}
	}
}

// The run's own context ending while dependencies are in flight still fails
// the page: a cancellation this node did not choose is not a skipped item.
func TestGASPOuterCancellationStillFailsThePageOverHTTP(t *testing.T) {
	f := newTravFixture(t, 0)
	big := addFanInRoot(t, f, 8, 50)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var once atomic.Bool
	srv, _ := fanInServer(t, f, big, 5*time.Second, func() {
		if once.CompareAndSwap(false, true) {
			go func() { time.Sleep(50 * time.Millisecond); cancel() }()
		}
	})
	chain, _ := gaspTestChain(srv, false)
	provider := gasp.NewGASP(gasp.Params{Storage: f.storage, Remote: chain, Unidirectional: true, Concurrency: 1, Topic: "tm_test"})
	defer provider.Close()
	ctx = withGASPGraphLimits(ctx, gaspGraphLimits{nodes: 4096, bytes: 1 << 30})
	start := time.Now()
	err := syncGASPPage(ctx, provider, 1, slog.Default(), "[test]", &gaspSkipRecord{})
	if err == nil {
		t.Fatal("the page completed although the run was cancelled")
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("the cancelled page took %v", time.Since(start))
	}
	if !gaspFailureFailsPage(ctx, err) {
		t.Fatalf("a cancelled run does not fail the page: %v", err)
	}
}

type hostRewriteClient struct {
	base *url.URL
	c    *http.Client
}

func (r hostRewriteClient) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "source.invalid" {
		u := *req.URL
		u.Scheme, u.Host = r.base.Scheme, r.base.Host
		req = req.Clone(req.Context())
		req.URL = &u
		req.Host = r.base.Host
	}
	return r.c.Do(req)
}

func paddedOutput(pad int) *transaction.TransactionOutput {
	ret := &script.Script{}
	_ = ret.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = ret.AppendPushData(make([]byte, pad))
	return &transaction.TransactionOutput{Satoshis: 0, LockingScript: ret}
}

// The honest shape: a root spends 100 outputs of one 171 KB parent, which is
// one transaction of 171 KB but 100 requested outputs, so it is over the byte
// budget. Several such roots on one page, a small root after them, a real
// engine on each side and real HTTP with latency: the page completes, nothing
// logs a backoff, and the small root is held.
func TestRealEngineManyOutputsOfOneParentNeverBackOffThePeer(t *testing.T) {
	lock := script.Script{script.OpTRUE}
	empty := script.Script{}
	for trial := 0; trial < 2; trial++ {
		source, sourceStore := newMemberSyncEngine(t, false)
		manager := graphTestManager{always: map[chainhash.Hash]bool{}}
		for n := 0; n < 12; n++ {
			g := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 90_000 + uint64(trial*100+n), LockingScript: &lock})
			x := transaction.NewTransaction()
			x.AddInputFromTx(g, 0, nil)
			x.Inputs[0].UnlockingScript = &empty
			for i := 0; i < 100; i++ {
				x.AddOutput(&transaction.TransactionOutput{Satoshis: 100, LockingScript: &lock})
			}
			x.AddOutput(paddedOutput(170_000))
			root := transaction.NewTransaction()
			for i := 0; i < 100; i++ {
				root.AddInputFromTx(x, uint32(i), nil)
				root.Inputs[i].UnlockingScript = &empty
			}
			root.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: &lock})
			submitGraphTx(t, source, sourceStore, root, int64(1000+n))
			manager.always[*root.TxID()] = true
		}
		small := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 7_000 + uint64(trial), LockingScript: &lock})
		smallRoot := unminedSpend(small, 6_000)
		submitGraphTx(t, source, sourceStore, smallRoot, 2000)
		manager.always[*smallRoot.TxID()] = true
		good := transaction.Outpoint{Txid: *smallRoot.TxID(), Index: 0}
		target, targetStore := newStandardSyncTarget(t)
		target.RegisterTopicManager(memberSyncTestTopic, manager)
		inner := canonicalGASPMux(source)
		var served atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Staggered replies, so the requests in flight finish one after
			// another and some are still pending when one goes over budget.
			time.Sleep(time.Duration(1+served.Add(1)*5%4*3) * time.Millisecond)
			inner.ServeHTTP(w, r)
		}))
		base, _ := url.Parse(srv.URL)
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
		_ = syncStandardPeersOnce(t.Context(), target, hostRewriteClient{base: base, c: srv.Client()}, logger, nil, backoff)
		srv.Close()
		if strings.Contains(logs.String(), "backing off") {
			t.Fatalf("trial %d: the sync backed the peer off:\n%s", trial, logs.String())
		}
		if !held(t, targetStore, good) {
			t.Fatalf("trial %d: the small root after the refused ones was not held", trial)
		}
	}
}
