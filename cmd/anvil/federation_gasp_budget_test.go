package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// addFanInRoot adds a root that spends output 0 of each of k distinct plain
// parents, and returns it. The fake topic admits it as a root; its parents are
// plain.
func addFanInRoot(t *testing.T, f *travFixture, k int, score float64) transaction.Outpoint {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	unlock := script.Script{}
	root := transaction.NewTransaction()
	for i := 0; i < k; i++ {
		parent := transaction.NewTransaction()
		seed := chainhash.HashH([]byte{byte(k), byte(i), byte(score)})
		parent.AddInput(&transaction.TransactionInput{SourceTXID: &seed, SourceTxOutIndex: 0, UnlockingScript: &unlock, SequenceNumber: 0xffffffff})
		parent.AddOutput(&transaction.TransactionOutput{Satoshis: uint64(1000 + i), LockingScript: &lock})
		f.remote.nodes[transaction.Outpoint{Txid: *parent.TxID(), Index: 0}] = &gasp.Node{RawTx: parent.Hex(), OutputIndex: 0}
		root.AddInputFromTx(parent, 0, nil)
		root.Inputs[i].UnlockingScript = &unlock
	}
	root.AddOutput(&transaction.TransactionOutput{Satoshis: 500, LockingScript: &lock})
	outpoint := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	f.storage.roots[outpoint] = true
	f.remote.nodes[outpoint] = &gasp.Node{RawTx: root.Hex(), OutputIndex: 0}
	f.remote.roots = append(f.remote.roots, &gasp.Output{Txid: outpoint.Txid, OutputIndex: 0, Score: score})
	return outpoint
}

// runStorage syncs one page through the production remote chain with the given
// storage and context.
func (f *travFixture) runStorage(ctx context.Context, t *testing.T, storage gasp.Storage) (error, *gaspSkipRecord) {
	t.Helper()
	unavailable := newUnavailableSkippingRemote(f.remote, "peer", "tm_test", gaspstatus.New(0))
	f.chain = newGASPNodeCacheRemote(unavailable)
	provider := gasp.NewGASP(gasp.Params{Storage: storage, Remote: f.chain, Unidirectional: true, Concurrency: 1, Topic: "tm_test"})
	defer provider.Close()
	skips := &gaspSkipRecord{}
	err := syncGASPPage(ctx, provider, 1, slog.Default(), "[test]", skips)
	return err, skips
}

// A root whose graph is over the node limit is refused as an item: the page
// completes, the root's graph is discarded and never finalized, and a normal
// root on the same page is admitted.
func TestGASPRootOverTheNodeLimitIsSkippedAndThePageCompletes(t *testing.T) {
	f := newTravFixture(t, 1)
	big := addFanInRoot(t, f, 8, 50)
	ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{nodes: 4, bytes: 1 << 30})
	err, skips := f.runStorage(ctx, t, f.storage)
	if err != nil {
		t.Fatalf("an over-limit root failed the page: %v", err)
	}
	if skips.total != 1 || len(skips.items) != 1 || skips.items[0].outpoint != big {
		t.Fatalf("skips = %+v, want exactly the fan-in root", skips.items)
	}
	if f.storage.finalized[big] || !f.storage.discarded[big] {
		t.Fatalf("the over-limit root: finalized=%v discarded=%v, want refused and discarded", f.storage.finalized[big], f.storage.discarded[big])
	}
	if !f.storage.finalized[f.roots[0]] {
		t.Fatal("the normal root on the page was not admitted")
	}
	if gaspFailureFailsPage(t.Context(), errors.Join(errGASPGraphTooLarge)) {
		t.Fatal("a graph-too-large refusal is classified as a page failure")
	}
}

// The same for bytes: the limit is on what is fetched for one root, counted
// as the replies arrive.
func TestGASPRootOverTheByteLimitIsSkippedAndThePageCompletes(t *testing.T) {
	f := newTravFixture(t, 1)
	big := addFanInRoot(t, f, 8, 50)
	normal := 0
	for _, outpoint := range []transaction.Outpoint{f.roots[0], f.parent} {
		normal += gaspNodeSize(f.remote.nodes[outpoint])
	}
	ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{nodes: 4096, bytes: normal})
	err, skips := f.runStorage(ctx, t, f.storage)
	if err != nil {
		t.Fatalf("an over-limit root failed the page: %v", err)
	}
	if skips.total != 1 || skips.items[0].outpoint != big {
		t.Fatalf("skips = %+v, want exactly the fan-in root", skips.items)
	}
	if f.storage.finalized[big] || !f.storage.finalized[f.roots[0]] {
		t.Fatalf("finalized: big=%v normal=%v", f.storage.finalized[big], f.storage.finalized[f.roots[0]])
	}
}

// Exactly at the limit is admitted: the limit is a maximum, not an exclusive
// bound.
func TestGASPRootAtTheLimitsIsAdmitted(t *testing.T) {
	f := newTravFixture(t, 1)
	size := 0
	for _, outpoint := range []transaction.Outpoint{f.roots[0], f.parent} {
		size += gaspNodeSize(f.remote.nodes[outpoint])
	}
	ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{nodes: 2, bytes: size})
	err, skips := f.runStorage(ctx, t, f.storage)
	if err != nil || skips.total != 0 || !f.storage.finalized[f.roots[0]] {
		t.Fatalf("a root exactly at the limits: err=%v skips=%d finalized=%v", err, skips.total, f.storage.finalized[f.roots[0]])
	}
}

// orderStorage records the order nodes are stored in.
type orderStorage struct {
	*travStorage
	mu    sync.Mutex
	order []transaction.Outpoint
}

func (s *orderStorage) AppendToGraph(ctx context.Context, node *gasp.Node, spentBy *transaction.Outpoint) error {
	tx, err := transaction.NewTransactionFromHex(node.RawTx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.order = append(s.order, transaction.Outpoint{Txid: *tx.TxID(), Index: node.OutputIndex})
	s.mu.Unlock()
	return s.travStorage.AppendToGraph(ctx, node, spentBy)
}

// A root's dependencies are fetched at most four at a time, more than one at a
// time, and stored in outpoint order whatever order they arrive in.
func TestGASPDependenciesAreFetchedFourAtATimeAndStoredInOrder(t *testing.T) {
	for run := 0; run < 10; run++ {
		f := newTravFixture(t, 0)
		root := addFanInRoot(t, f, 12, 7)
		storage := &orderStorage{travStorage: f.storage}
		err, skips := f.runStorage(t.Context(), t, storage)
		if err != nil || skips.total != 0 || !f.storage.finalized[root] {
			t.Fatalf("run %d: err=%v skips=%d finalized=%v", run, err, skips.total, f.storage.finalized[root])
		}
		if peak := f.remote.maxInflight.Load(); peak > gaspDependencyFetches {
			t.Fatalf("run %d: %d dependency fetches at once, want at most %d", run, peak, gaspDependencyFetches)
		}
		if len(storage.order) != 13 || storage.order[0] != root {
			t.Fatalf("run %d: stored %d nodes, first %v", run, len(storage.order), storage.order[0])
		}
		deps := storage.order[1:]
		if !sort.SliceIsSorted(deps, func(i, j int) bool {
			if c := bytes.Compare(deps[i].Txid[:], deps[j].Txid[:]); c != 0 {
				return c < 0
			}
			return deps[i].Index < deps[j].Index
		}) {
			t.Fatalf("run %d: dependencies were stored out of outpoint order: %v", run, deps)
		}
	}
	f := newTravFixture(t, 0)
	addFanInRoot(t, f, 12, 7)
	if err, _ := f.runStorage(t.Context(), t, f.storage); err != nil {
		t.Fatal(err)
	}
	if peak := f.remote.maxInflight.Load(); peak < 2 {
		t.Fatalf("the dependencies were fetched one at a time (peak %d), want some concurrency", peak)
	}
}

// A dependency's failure, among fetches in flight, still ends its root: the
// root is not finalized and the error is not swallowed.
func TestGASPDependencyFailureAmongConcurrentFetchesEndsTheRoot(t *testing.T) {
	f := newTravFixture(t, 0)
	root := addFanInRoot(t, f, 6, 9)
	node := f.remote.nodes[root]
	tx, _ := transaction.NewTransactionFromHex(node.RawTx)
	failing := transaction.Outpoint{Txid: *tx.Inputs[3].SourceTXID, Index: 0}
	f.remote.errs[failing] = errors.New("peer down")
	err, skips := f.runStorage(t.Context(), t, f.storage)
	if err == nil && skips.total == 0 {
		t.Fatal("a dependency error was swallowed")
	}
	if f.storage.finalized[root] {
		t.Fatal("a root with a failed dependency was finalized")
	}
}
