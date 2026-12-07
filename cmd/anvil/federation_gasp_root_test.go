package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// submitUnminedChain admits, on eng, the root of a chain of depth unmined
// transactions that ends on the mined funding output: root spends a spend of a
// spend, and so on. Only the root's output is a held output on eng (the others
// are inside the root's BEEF), so a peer asked for a dependency under the
// parent's graph id finds nothing held there.
func submitUnminedChain(t *testing.T, eng *engine.Engine, store *anvilstorage.Storage, depth int, at int64, ingress provenance.Ingress) transaction.Outpoint {
	t.Helper()
	return submitUnminedChainOf(t, eng, store, depth, at, ingress, 50_000)
}

// submitUnminedChainOf is submitUnminedChain with the first output's amount
// chosen, so two chains differ.
func submitUnminedChainOf(t *testing.T, eng *engine.Engine, store *anvilstorage.Storage, depth int, at int64, ingress provenance.Ingress, sats uint64) transaction.Outpoint {
	t.Helper()
	store.SetClock(func() time.Time { return time.Unix(at, 0) })
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: sats, LockingScript: &lock})
	for level := 1; level < depth; level++ {
		next := transaction.NewTransaction()
		next.AddInputFromTx(tx, 0, nil)
		empty := script.Script{}
		next.Inputs[0].UnlockingScript = &empty
		next.AddOutput(&transaction.TransactionOutput{Satoshis: sats - uint64(level)*1_000, LockingScript: &lock})
		tx = next
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	submitMemberFixTx(t, eng, tx, atomic, ingress)
	return transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
}

func memberHandlerMux(source *engine.Engine) *http.ServeMux {
	handlers := v3engine.NewHandlers(source)
	mux := http.NewServeMux()
	mux.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	return mux
}

// An unmined graph of depth 2 or 3 syncs end to end through the real handlers
// on both routes: the dependency is requested under the root's graph id, which
// the serving node holds, instead of under an unmined parent it does not.
func TestStandardGASPSyncsUnminedGraphsOfDepth(t *testing.T) {
	for _, depth := range []int{2, 3} {
		t.Run(fmt.Sprintf("depth%d", depth), func(t *testing.T) {
			source, sourceStore := newMemberSyncEngine(t, false)
			root := submitUnminedChain(t, source, sourceStore, depth, 1000, provenance.IngressPublic)
			target, targetStore := newStandardSyncTarget(t)
			client := &gaspPeerClient{handler: canonicalGASPMux(source)}
			backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
			if err := syncStandardPeersOnce(t.Context(), target, client, slog.Default(), nil, backoff); err != nil {
				t.Fatalf("standard sync: %v", err)
			}
			if !held(t, targetStore, root) {
				t.Fatalf("depth %d root was not admitted", depth)
			}
			cursor, err := targetStore.GetLastInteraction(t.Context(), standardSyncPeer, memberSyncTestTopic)
			if err != nil || cursor != 1000 {
				t.Fatalf("cursor = %v, err = %v; want 1000", cursor, err)
			}
			if !backoff.Allow(standardSyncPeer, memberSyncTestTopic) {
				t.Fatal("a served graph put the pair into backoff")
			}
			assertOnlyRootGraph(t, client, root, depth+1)
		})
	}
}

func TestMemberGASPSyncsUnminedGraphsOfDepth(t *testing.T) {
	for _, depth := range []int{2, 3} {
		t.Run(fmt.Sprintf("depth%d", depth), func(t *testing.T) {
			source, sourceStore := newMemberSyncEngine(t, true)
			root := submitUnminedChain(t, source, sourceStore, depth, 1000, provenance.IngressMember)
			target, targetStore := newMemberSyncEngine(t, true)
			peer := "http://member.invalid"
			client := &gaspPeerClient{handler: memberHandlerMux(source)}
			backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
			logger, _ := backoffTestLogger()
			skipped, err := runBackedOffGASPPull(t.Context(), backoff, logger, peer, memberSyncTestTopic, func() (bool, error) {
				return syncNamedPeerProgress(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, logger, nil)
			})
			if skipped || err != nil {
				t.Fatalf("member sync: skipped=%v err=%v", skipped, err)
			}
			if !held(t, targetStore, root) {
				t.Fatalf("depth %d root was not admitted", depth)
			}
			score, after, cerr := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
			if cerr != nil || score != 1000 || after == nil || !after.Equal(&root) {
				t.Fatalf("cursor = %v/%v, err = %v; want 1000/%v", score, after, cerr, root)
			}
			if !backoff.Allow(peer, memberSyncTestTopic) {
				t.Fatal("a served graph put the pair into backoff")
			}
			assertOnlyRootGraph(t, client, root, depth+1)
		})
	}
}

// assertOnlyRootGraph checks every node request, the root's own and each
// dependency's, named the root as its graph id: depth unmined transactions and
// the mined funding transaction under them.
func assertOnlyRootGraph(t *testing.T, client *gaspPeerClient, root transaction.Outpoint, requests int) {
	t.Helper()
	graphs, _ := client.take()
	if len(graphs) != 1 || graphs[root.String()] != requests {
		t.Fatalf("node requests by graph id = %v; want %d, all under the root %s", graphs, requests, root)
	}
}

// scriptedRemote answers RequestNode from a script and records each call.
type scriptedRemote struct {
	gasp.Remote
	mu    sync.Mutex
	calls [][2]transaction.Outpoint
	// notFoundFor makes the call answer 404 when it returns true.
	notFoundFor func(graphID, outpoint transaction.Outpoint) bool
}

func (r *scriptedRemote) RequestNode(_ context.Context, graphID, outpoint *transaction.Outpoint, _ bool) (*gasp.Node, error) {
	g := *outpoint
	if graphID != nil {
		g = *graphID
	}
	r.mu.Lock()
	r.calls = append(r.calls, [2]transaction.Outpoint{g, *outpoint})
	r.mu.Unlock()
	if r.notFoundFor != nil && r.notFoundFor(g, *outpoint) {
		return nil, &util.HTTPError{StatusCode: http.StatusNotFound, Err: errors.New("node not found")}
	}
	return &gasp.Node{GraphID: &g}, nil
}

func testOutpoint(n byte) transaction.Outpoint {
	return transaction.Outpoint{Txid: chainhash.HashH([]byte{n}), Index: 0}
}

func TestRootGraphRemoteAsksForDependenciesUnderTheRoot(t *testing.T) {
	root, mid, leaf := testOutpoint(1), testOutpoint(2), testOutpoint(3)
	inner := &scriptedRemote{}
	remote := newRootGraphRemote(inner)
	ctx := t.Context()
	for _, step := range []struct{ graph, out *transaction.Outpoint }{
		{nil, &root}, {&root, &mid}, {&mid, &leaf},
	} {
		if _, err := remote.RequestNode(ctx, step.graph, step.out, true); err != nil {
			t.Fatal(err)
		}
	}
	want := [][2]transaction.Outpoint{{root, root}, {root, mid}, {root, leaf}}
	if fmt.Sprint(inner.calls) != fmt.Sprint(want) {
		t.Fatalf("calls = %v; want every request under the root %v", inner.calls, want)
	}
	// A parent it did not serve keeps the pinned engine's parent graph id.
	stranger := testOutpoint(9)
	if _, err := remote.RequestNode(ctx, &stranger, &leaf, true); err != nil {
		t.Fatal(err)
	}
	if last := inner.calls[len(inner.calls)-1]; last != [2]transaction.Outpoint{stranger, leaf} {
		t.Fatalf("a parent it never served was rewritten: %v", last)
	}
}

// A peer that answers the root form with 404 is asked once more with the
// parent form, and a peer that refuses both is not asked a third time.
func TestRootGraphRemoteFallsBackToTheParentFormOnce(t *testing.T) {
	root, mid, leaf := testOutpoint(1), testOutpoint(2), testOutpoint(3)
	inner := &scriptedRemote{notFoundFor: func(graph, out transaction.Outpoint) bool { return graph == root && out == leaf }}
	remote := newRootGraphRemote(inner)
	ctx := t.Context()
	for _, step := range []struct{ graph, out *transaction.Outpoint }{{nil, &root}, {&root, &mid}} {
		if _, err := remote.RequestNode(ctx, step.graph, step.out, true); err != nil {
			t.Fatal(err)
		}
	}
	before := len(inner.calls)
	if _, err := remote.RequestNode(ctx, &mid, &leaf, true); err != nil {
		t.Fatalf("parent-form fallback: %v", err)
	}
	if got := inner.calls[before:]; fmt.Sprint(got) != fmt.Sprint([][2]transaction.Outpoint{{root, leaf}, {mid, leaf}}) {
		t.Fatalf("calls = %v; want the root form, then the parent form", got)
	}
	inner.notFoundFor = func(_, _ transaction.Outpoint) bool { return true }
	other := testOutpoint(4)
	before = len(inner.calls)
	if _, err := remote.RequestNode(ctx, &mid, &other, true); gaspHTTPStatus(err) != http.StatusNotFound {
		t.Fatalf("both forms refused: err = %v, want the 404", err)
	}
	if n := len(inner.calls) - before; n != 2 {
		t.Fatalf("a refused dependency was requested %d times, want 2", n)
	}
}

func TestRootGraphRemoteMapIsBounded(t *testing.T) {
	remote := newRootGraphRemote(&scriptedRemote{})
	for i := 0; i < rootGraphCap+10; i++ {
		remote.remember(transaction.Outpoint{Txid: chainhash.HashH([]byte(fmt.Sprint(i))), Index: 1}, testOutpoint(1))
	}
	if n := len(remote.roots); n != rootGraphCap {
		t.Fatalf("remembered %d outpoints, want the cap %d", n, rootGraphCap)
	}
	remote.ResetRemembered()
	if len(remote.roots) != 0 {
		t.Fatal("ResetRemembered left entries")
	}
}

// refusingDependencies answers every dependency request (a graph id other than
// the requested transaction) with the 404 a server gives for a graph it does
// not hold.
type refusingDependencies struct{ inner *gaspPeerClient }

func (c refusingDependencies) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/member/requestForeignGASPNode" {
		raw, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(raw))
		var wire struct {
			GraphID *transaction.Outpoint `json:"graphID"`
			Txid    string                `json:"txid"`
		}
		if json.Unmarshal(raw, &wire) == nil && wire.GraphID != nil && wire.GraphID.Txid.String() != wire.Txid {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Request: request,
				Body: io.NopCloser(strings.NewReader(`{"error":"node not found"}`))}, nil
		}
	}
	return c.inner.Do(request)
}

// B-R2-1: on the member route a 404 for a dependency is an item refusal, as on
// the standard route. The pair's cursor advances past the output it cannot
// serve and the pair does not back off. A 404 for a root's own node request
// still holds (TestMemberNode404DoesNotTriggerCanonicalFallback).
func TestMemberDependency404RefusesTheItemAndTheCursorAdvances(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, true)
	root := submitUnminedChain(t, source, sourceStore, 2, 1000, provenance.IngressMember)
	later := submitSpendAt(t, source, sourceStore, 2000, 2000, provenance.IngressMember)
	target, targetStore := newMemberSyncEngine(t, true)
	peer := "http://member.invalid"
	client := refusingDependencies{inner: &gaspPeerClient{handler: memberHandlerMux(source)}}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	logger, _ := backoffTestLogger()
	for run := 0; run < 2; run++ {
		skipped, err := runBackedOffGASPPull(t.Context(), backoff, logger, peer, memberSyncTestTopic, func() (bool, error) {
			return syncNamedPeerProgress(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, logger, nil)
		})
		if skipped || err != nil {
			t.Fatalf("run %d: skipped=%v err=%v; a dependency 404 must not fail the run", run, skipped, err)
		}
	}
	score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
	if err != nil || score != 2000 || after == nil || !after.Equal(&later) {
		t.Fatalf("cursor = %v/%v, err = %v; want it past both outputs (2000/%v)", score, after, err, later)
	}
	if held(t, targetStore, root) {
		t.Fatal("the output whose dependency the peer cannot serve was admitted")
	}
	if !backoff.Allow(peer, memberSyncTestTopic) {
		t.Fatal("a dependency 404 put the pair into backoff")
	}
}
