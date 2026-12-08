package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// graphTestManager is a topic that admits output 0 of chosen transactions
// only: always for an "always" transaction, and for a "needsCoin" one only when
// it spends a coin the topic already admitted.
type graphTestManager struct {
	always    map[chainhash.Hash]bool
	needsCoin map[chainhash.Hash]bool
}

func (m graphTestManager) IdentifyAdmissibleOutputs(_ context.Context, _ *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	if m.always[*txid] || (m.needsCoin[*txid] && len(previousCoins) > 0) {
		return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
	}
	return overlay.AdmittanceInstructions{}, nil
}

func (graphTestManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (graphTestManager) GetDocumentation() string       { return "" }
func (graphTestManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

// outpointCountingClient serves GASP from a handler and counts the node
// requests by the outpoint asked for.
type outpointCountingClient struct {
	handler http.Handler

	mu    sync.Mutex
	asked map[transaction.Outpoint]int
}

func (c *outpointCountingClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/requestForeignGASPNode" {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		var wire gasp.NodeRequest
		if json.Unmarshal(body, &wire) == nil && wire.Txid != nil {
			c.mu.Lock()
			if c.asked == nil {
				c.asked = make(map[transaction.Outpoint]int)
			}
			c.asked[transaction.Outpoint{Txid: *wire.Txid, Index: wire.OutputIndex}]++
			c.mu.Unlock()
		}
	}
	return syncHandlerClient{handler: c.handler}.Do(request)
}

func (c *outpointCountingClient) requests(outpoint transaction.Outpoint) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked[outpoint]
}

// unminedSpend is a transaction spending output 0 of parent, unmined, with one
// output of the given amount.
func unminedSpend(parent *transaction.Transaction, sats uint64) *transaction.Transaction {
	lock := script.Script{script.OpTRUE}
	empty := script.Script{}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(parent, 0, nil)
	tx.Inputs[0].UnlockingScript = &empty
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: &lock})
	return tx
}

func submitGraphTx(t *testing.T, eng *engine.Engine, store *anvilstorage.Storage, tx *transaction.Transaction, at int64) {
	t.Helper()
	store.SetClock(func() time.Time { return time.Unix(at, 0) })
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	submitMemberFixTx(t, eng, tx, atomic, provenance.IngressPublic)
}

func syncGraphTarget(t *testing.T, source *engine.Engine, target *engine.Engine, client http.Handler) *outpointCountingClient {
	t.Helper()
	counting := &outpointCountingClient{handler: client}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	if err := syncStandardPeersOnce(t.Context(), target, counting, slog.Default(), nil, backoff); err != nil {
		t.Fatalf("standard sync: %v", err)
	}
	return counting
}

// The real engine and storage, a topic that admits only the roots, and several
// unmined roots that spend one unmined plain parent the topic never admits.
// Every root must end up held, and the shared parent is fetched from the peer
// once. Before the root-only traversal each root's dependency walk completed
// the parent as a graph of its own, which the topic refused, and refused the
// advert with it.
func TestRealEngineAdmitsRootsSharingAnUnadmittedUnminedParent(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	lock := script.Script{script.OpTRUE}
	parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 90_000, LockingScript: &lock})
	parentOut := transaction.Outpoint{Txid: *parent.TxID(), Index: 0}
	manager := graphTestManager{always: map[chainhash.Hash]bool{}}
	var roots []transaction.Outpoint
	for i := 0; i < 4; i++ {
		root := unminedSpend(parent, 80_000-uint64(i))
		submitGraphTx(t, source, sourceStore, root, int64(1000+i))
		manager.always[*root.TxID()] = true
		roots = append(roots, transaction.Outpoint{Txid: *root.TxID(), Index: 0})
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)

	client := syncGraphTarget(t, source, target, canonicalGASPMux(source))
	for _, root := range roots {
		if !held(t, targetStore, root) {
			t.Fatalf("root %s was not admitted", root)
		}
	}
	if held(t, targetStore, parentOut) {
		t.Fatal("the parent the topic does not admit was stored as an output")
	}
	if got := client.requests(parentOut); got != 1 {
		t.Fatalf("the shared parent was requested %d times, want once", got)
	}
}

// A topic whose admission of the root needs an ancestor the same graph admits:
// the ancestor is not held when the root is checked (only the root's graph is
// completed), so the anchor check must count the graph's own admitted coins.
func TestRealEngineAdmitsARootThatNeedsATopicalAncestorInItsGraph(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	lock := script.Script{script.OpTRUE}
	ancestor := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 90_000, LockingScript: &lock})
	root := unminedSpend(ancestor, 80_000)
	submitGraphTx(t, source, sourceStore, root, 1000)
	rootOut := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	manager := graphTestManager{
		always:    map[chainhash.Hash]bool{*ancestor.TxID(): true},
		needsCoin: map[chainhash.Hash]bool{*root.TxID(): true},
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)

	syncGraphTarget(t, source, target, canonicalGASPMux(source))
	if !held(t, targetStore, rootOut) {
		t.Fatal("a root that needs a topical ancestor of its own graph was not admitted")
	}
}
