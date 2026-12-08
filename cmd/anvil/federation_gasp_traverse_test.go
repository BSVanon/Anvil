package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// travRemote serves a fixed page of roots and the nodes behind them, and
// records every node request.
type travRemote struct {
	mu     sync.Mutex
	roots  []*gasp.Output
	nodes  map[transaction.Outpoint]*gasp.Node
	errs   map[transaction.Outpoint]error
	asked  map[transaction.Outpoint]int
	graphs map[transaction.Outpoint][]transaction.Outpoint
	// graphOverride, when set, is the graph id every served node claims.
	graphOverride *transaction.Outpoint
	// swap serves the node of another outpoint for an outpoint asked for.
	swap map[transaction.Outpoint]transaction.Outpoint
	// notFoundUnder makes a request for the outpoint answer 404 when it is
	// made under the graph.
	notFoundUnder map[transaction.Outpoint]transaction.Outpoint
	inflight      atomic.Int32
	maxInflight   atomic.Int32
}

func (r *travRemote) GetInitialResponse(context.Context, *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	return &gasp.InitialResponse{UTXOList: r.roots}, nil
}

func (r *travRemote) GetInitialReply(context.Context, *gasp.InitialResponse) (*gasp.InitialReply, error) {
	return &gasp.InitialReply{}, nil
}

func (r *travRemote) SubmitNode(context.Context, *gasp.Node) (*gasp.NodeResponse, error) {
	return nil, errors.New("unexpected SubmitNode")
}

func (r *travRemote) RequestNode(_ context.Context, graphID, outpoint *transaction.Outpoint, _ bool) (*gasp.Node, error) {
	now := r.inflight.Add(1)
	defer r.inflight.Add(-1)
	for seen := r.maxInflight.Load(); now > seen && !r.maxInflight.CompareAndSwap(seen, now); seen = r.maxInflight.Load() {
	}
	time.Sleep(time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked[*outpoint]++
	r.graphs[*outpoint] = append(r.graphs[*outpoint], *graphID)
	if err := r.errs[*outpoint]; err != nil {
		return nil, err
	}
	if under, ok := r.notFoundUnder[*outpoint]; ok && under == *graphID {
		return nil, &util.HTTPError{StatusCode: http.StatusNotFound, Err: errors.New("not served under this graph")}
	}
	serve := *outpoint
	if other, ok := r.swap[*outpoint]; ok {
		serve = other
	}
	node := *r.nodes[serve]
	node.GraphID = graphID
	if r.graphOverride != nil {
		node.GraphID = r.graphOverride
	}
	return &node, nil
}

// travStorage admits a root by its anchor and records what is stored and
// completed. Only a root's transaction asks for its inputs (every input, as
// Anvil's storage does for a node with no proof), and a graph whose id is not
// a root fails its anchor the way a plain parent does on a topic.
type travStorage struct {
	mu        sync.Mutex
	roots     map[transaction.Outpoint]bool
	expand    map[transaction.Outpoint]bool
	refuse    map[transaction.Outpoint]bool
	appended  map[transaction.Outpoint][]transaction.Outpoint
	validated []transaction.Outpoint
	finalized map[transaction.Outpoint]bool
	discarded map[transaction.Outpoint]bool
}

func (s *travStorage) FindKnownUTXOs(context.Context, float64, uint32) ([]*gasp.Output, error) {
	return nil, nil
}

func (s *travStorage) HasOutputs(_ context.Context, outpoints []*transaction.Outpoint) ([]bool, error) {
	return make([]bool, len(outpoints)), nil
}

func (s *travStorage) HydrateGASPNode(context.Context, *transaction.Outpoint, *transaction.Outpoint, bool) (*gasp.Node, error) {
	return nil, errors.New("unexpected HydrateGASPNode")
}

func (s *travStorage) FindNeededInputs(_ context.Context, node *gasp.Node) (*gasp.NodeResponse, error) {
	response := &gasp.NodeResponse{RequestedInputs: map[transaction.Outpoint]*gasp.NodeResponseData{}}
	tx, err := transaction.NewTransactionFromHex(node.RawTx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	isRoot := s.roots[transaction.Outpoint{Txid: *tx.TxID(), Index: node.OutputIndex}]
	s.mu.Unlock()
	if !isRoot && !s.expand[transaction.Outpoint{Txid: *tx.TxID(), Index: node.OutputIndex}] {
		return response, nil
	}
	for _, input := range tx.Inputs {
		response.RequestedInputs[transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}] = &gasp.NodeResponseData{}
	}
	return response, nil
}

func (s *travStorage) AppendToGraph(_ context.Context, node *gasp.Node, spentBy *transaction.Outpoint) error {
	var parent transaction.Outpoint
	if spentBy != nil {
		parent = *spentBy
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	graph := *node.GraphID
	s.appended[graph] = append(s.appended[graph], parent)
	return nil
}

func (s *travStorage) ValidateGraphAnchor(_ context.Context, graphID *transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.validated = append(s.validated, *graphID)
	if !s.roots[*graphID] || s.refuse[*graphID] {
		return gasp.ErrGraphNoTopicalAdmittance
	}
	return nil
}

func (s *travStorage) DiscardGraph(_ context.Context, graphID *transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discarded[*graphID] = true
	return nil
}

func (s *travStorage) FinalizeGraph(_ context.Context, graphID *transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finalized[*graphID] = true
	return nil
}

type travFixture struct {
	remote  *travRemote
	storage *travStorage
	parent  transaction.Outpoint
	// grand is the parent's own input, a node one level deeper.
	grand transaction.Outpoint
	roots []transaction.Outpoint
	chain *gaspNodeCacheRemote
}

// newTravFixture builds n roots that each spend output 0 of one plain parent
// that the fake topic does not admit.
func newTravFixture(t *testing.T, n int) *travFixture {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	unlock := script.Script{}
	unlockEmpty := script.Script{}
	funding := transaction.NewTransaction()
	seed := transaction.Outpoint{Txid: chainhash.HashH([]byte("funding")), Index: 0}
	funding.AddInput(&transaction.TransactionInput{SourceTXID: &seed.Txid, SourceTxOutIndex: 0, UnlockingScript: &unlockEmpty, SequenceNumber: 0xffffffff})
	funding.AddOutput(&transaction.TransactionOutput{Satoshis: 100_000, LockingScript: &lock})
	parentTx := transaction.NewTransaction()
	parentTx.AddInputFromTx(funding, 0, nil)
	parentTx.Inputs[0].UnlockingScript = &unlock
	parentTx.AddOutput(&transaction.TransactionOutput{Satoshis: 90_000, LockingScript: &lock})
	f := &travFixture{
		remote: &travRemote{nodes: map[transaction.Outpoint]*gasp.Node{}, errs: map[transaction.Outpoint]error{},
			asked: map[transaction.Outpoint]int{}, graphs: map[transaction.Outpoint][]transaction.Outpoint{},
			swap: map[transaction.Outpoint]transaction.Outpoint{}, notFoundUnder: map[transaction.Outpoint]transaction.Outpoint{}},
		storage: &travStorage{roots: map[transaction.Outpoint]bool{}, expand: map[transaction.Outpoint]bool{}, refuse: map[transaction.Outpoint]bool{},
			appended: map[transaction.Outpoint][]transaction.Outpoint{}, finalized: map[transaction.Outpoint]bool{}, discarded: map[transaction.Outpoint]bool{}},
		parent: transaction.Outpoint{Txid: *parentTx.TxID(), Index: 0},
	}
	f.remote.nodes[f.parent] = &gasp.Node{RawTx: parentTx.Hex(), OutputIndex: 0}
	f.grand = transaction.Outpoint{Txid: *funding.TxID(), Index: 0}
	f.remote.nodes[f.grand] = &gasp.Node{RawTx: funding.Hex(), OutputIndex: 0}
	for i := 0; i < n; i++ {
		root := transaction.NewTransaction()
		root.AddInputFromTx(parentTx, 0, nil)
		root.Inputs[0].UnlockingScript = &unlock
		root.AddOutput(&transaction.TransactionOutput{Satoshis: 80_000 - uint64(i), LockingScript: &lock})
		outpoint := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
		f.roots = append(f.roots, outpoint)
		f.storage.roots[outpoint] = true
		f.remote.nodes[outpoint] = &gasp.Node{RawTx: root.Hex(), OutputIndex: 0}
		f.remote.roots = append(f.remote.roots, &gasp.Output{Txid: outpoint.Txid, OutputIndex: 0, Score: float64(i + 1)})
	}
	return f
}

// run syncs one page through the production remote chain (unavailable-skipping,
// node cache) and returns the page error and the skips.
func (f *travFixture) run(t *testing.T, concurrency int) (error, *gaspSkipRecord) {
	t.Helper()
	unavailable := newUnavailableSkippingRemote(f.remote, "peer", "tm_test", gaspstatus.New(0))
	f.chain = newGASPNodeCacheRemote(unavailable)
	provider := gasp.NewGASP(gasp.Params{Storage: f.storage, Remote: f.chain, Unidirectional: true, Concurrency: concurrency, Topic: "tm_test"})
	defer provider.Close()
	skips := &gaspSkipRecord{}
	err := syncGASPPage(t.Context(), provider, concurrency, slog.Default(), "[test]", skips)
	return err, skips
}

// Several unproven roots that spend one plain parent the topic does not admit
// are all admitted: the parent is stored into each root's graph and never
// completed on its own, and it is fetched from the peer once.
func TestGASPRootsSharingAnUnadmittedParentAreAllAdmitted(t *testing.T) {
	f := newTravFixture(t, 6)
	err, skips := f.run(t, 4)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	// Asked for 4, the page runs one root at a time: the pinned storage's temp
	// store is shared by outpoint and discarded by graph id.
	if got := f.remote.maxInflight.Load(); got != 1 {
		t.Fatalf("%d node requests were in flight at once, want the page serial", got)
	}
	if skips.mark() != 0 {
		t.Fatalf("roots were skipped: %v", skips.firstSince(0, 3))
	}
	for _, root := range f.roots {
		if !f.storage.finalized[root] {
			t.Fatalf("root %s was not admitted", root)
		}
		if got := f.storage.appended[root]; len(got) != 2 {
			t.Fatalf("root %s graph holds %d nodes, want the root and its parent", root, len(got))
		}
	}
	if len(f.storage.validated) != len(f.roots) {
		t.Fatalf("anchors validated for %v, want only the %d roots", f.storage.validated, len(f.roots))
	}
	if f.storage.finalized[f.parent] || f.storage.discarded[f.parent] {
		t.Fatal("the parent was completed as a graph of its own")
	}
	if got := f.remote.asked[f.parent]; got != 1 {
		t.Fatalf("parent requested %d times from the peer, want once per pass", got)
	}
	for _, graph := range f.remote.graphs[f.parent] {
		if graph == f.parent {
			t.Fatal("the parent was requested as its own graph")
		}
	}
}

// A dependency fetch that fails with a peer failure still fails the page, so
// its cursor does not move.
func TestGASPDependencyPeerFailureFailsThePage(t *testing.T) {
	for name, depErr := range map[string]error{
		"503":       &util.HTTPError{StatusCode: http.StatusServiceUnavailable, Err: errors.New("down")},
		"transport": &url.Error{Op: "Post", URL: "http://peer.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTravFixture(t, 3)
			f.remote.errs[f.parent] = depErr
			err, skips := f.run(t, 2)
			if err == nil {
				t.Fatal("the page completed past a failing peer")
			}
			if skips.mark() != 0 {
				t.Fatalf("a peer failure was recorded as a skipped item: %v", skips.firstSince(0, 3))
			}
		})
	}
}

// A root whose own anchor is refused is skipped and counted; the rest are
// admitted and the page completes.
func TestGASPRefusedRootIsSkippedAndThePageCompletes(t *testing.T) {
	f := newTravFixture(t, 3)
	f.storage.refuse[f.roots[1]] = true
	err, skips := f.run(t, 2)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if skips.mark() != 1 || skips.firstSince(0, 1)[0].outpoint != f.roots[1] {
		t.Fatalf("skips = %v, want only %s", skips.firstSince(0, 3), f.roots[1])
	}
	if f.storage.finalized[f.roots[1]] || !f.storage.finalized[f.roots[0]] || !f.storage.finalized[f.roots[2]] {
		t.Fatalf("finalized = %v", f.storage.finalized)
	}
}

// A dependency the peer reports permanently unavailable (410) skips its root
// as it did before, and does not fail the page.
func TestGASPPermanentlyUnavailableDependencySkipsTheRoot(t *testing.T) {
	f := newTravFixture(t, 2)
	f.remote.errs[f.parent] = &util.HTTPError{StatusCode: v3engine.GASPNodePermanentlyUnavailableStatus, Err: errors.New("gone")}
	err, skips := f.run(t, 2)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if skips.mark() != 2 {
		t.Fatalf("skipped %d roots, want 2", skips.mark())
	}
	for _, root := range f.roots {
		if f.storage.finalized[root] {
			t.Fatalf("root %s was admitted without its dependency", root)
		}
		if !f.storage.discarded[root] {
			t.Fatalf("root %s graph was not discarded", root)
		}
	}
}
