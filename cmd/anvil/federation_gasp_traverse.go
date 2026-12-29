package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sync/errgroup"
)

// processGASPRoot syncs one page root the way the canonical TypeScript GASP
// does (ts-stack gasp-core src/GASP.ts, the root loop at ~585-586 and
// processIncomingNode at ~810-824): the root's node is processed with its
// dependencies, and the graph is completed once, for the root only.
//
// The pinned engine (go-overlay-services v1.3.1, gasp/gasp.go:336-474) instead
// ran ProcessUTXOToCompletion on every dependency, which called CompleteGraph
// on it as if it were a topical root. A plain funding parent that the topic
// does not admit was refused (ErrGraphNoTopicalAdmittance) and the advert that
// spent it was refused with it, once per dependent. Here a dependency is only
// stored into the root's graph (AppendToGraph) and its own inputs are walked
// the same way; whether the graph is admitted is decided once, on the root.
//
// A dependency is requested under the root's graph id, and an error from one
// propagates and fails the root (canon). The root's graph is discarded on any
// exit that is not a completed graph, a panic included (CompleteGraph discards
// it itself, and a second discard is harmless).
//
// Where this differs from canon: a reply whose transaction is not the output
// asked for is refused. A dependency's metadata flag is the one the storage
// asked for, which is canon's (the pinned engine always sent true).
func processGASPRoot(ctx context.Context, provider *gasp.GASP, root *transaction.Outpoint) error {
	completed := false
	defer func() {
		if !completed {
			_ = provider.Storage.DiscardGraph(context.WithoutCancel(ctx), root)
		}
	}()
	node, err := provider.Remote.RequestNode(ctx, root, root, true)
	if err != nil {
		return fmt.Errorf("error with incoming UTXO %s: %w", root, err)
	}
	if err := checkGASPNodeOutpoint(node, root); err != nil {
		return fmt.Errorf("error with incoming UTXO %s: %w", root, err)
	}
	if precheck := gaspRootPrecheckFrom(ctx); precheck != nil {
		admitted, precheckErr := precheck.check(ctx, node.RawTx, root.Index)
		if precheckErr == nil && !admitted {
			// Refused as the full walk would refuse it at the end: a normal
			// outcome, not a failed item. The deferred discard cleans up.
			if stats := gaspRunStatsFrom(ctx); stats != nil {
				stats.notePrecheckRefusal()
			}
			return nil
		}
	}
	walk := &gaspWalk{
		provider: provider, root: root, seen: make(map[transaction.Outpoint]struct{}),
		budget: gaspRootBudget{limits: gaspGraphLimitsFrom(ctx)},
	}
	if err := walk.budget.addBytes(node); err != nil {
		return fmt.Errorf("error with incoming UTXO %s: %w", root, walk.tooLarge(err))
	}
	if err := walk.process(ctx, node, nil); err != nil {
		return fmt.Errorf("error processing incoming node %s: %w", root, err)
	}
	if err := provider.CompleteGraph(ctx, root); err != nil {
		return fmt.Errorf("error completing graph for %s: %w", root, err)
	}
	completed = true
	return nil
}

// gaspDependencyFetches is how many of one node's dependencies are fetched at
// once. Processing stays serial, in outpoint order.
const gaspDependencyFetches = 4

// gaspWalk is one root's traversal. seen and the node count are touched only by
// the serial processing; the fetches share nothing but the byte budget.
type gaspWalk struct {
	provider *gasp.GASP
	root     *transaction.Outpoint
	seen     map[transaction.Outpoint]struct{}
	budget   gaspRootBudget
}

func (w *gaspWalk) tooLarge(err error) error {
	return fmt.Errorf("%w (%d nodes, %d bytes allowed)", err, w.budget.limits.nodes, w.budget.limits.bytes)
}

func (w *gaspWalk) process(ctx context.Context, node *gasp.Node, spentBy *transaction.Outpoint) error {
	txid, err := gaspNodeTxID(node.RawTx)
	if err != nil {
		return err
	}
	here := transaction.Outpoint{Txid: *txid, Index: node.OutputIndex}
	if _, ok := w.seen[here]; ok {
		return nil
	}
	w.seen[here] = struct{}{}
	if err := w.budget.addNode(); err != nil {
		return w.tooLarge(err)
	}
	// The graph a node is stored under is the root's, whatever the peer put in
	// the reply.
	stored := *node
	stored.GraphID = w.root
	if err := w.provider.Storage.AppendToGraph(ctx, &stored, spentBy); err != nil {
		return err
	}
	needed, err := w.provider.Storage.FindNeededInputs(ctx, &stored)
	if err != nil {
		return err
	}
	if needed == nil || len(needed.RequestedInputs) == 0 {
		return nil
	}
	// The pinned FindNeededInputs returns a map, so its order is random. The
	// walk takes the inputs in outpoint order, so one graph is stored and
	// submitted the same way every time.
	inputs := make([]transaction.Outpoint, 0, len(needed.RequestedInputs))
	for input := range needed.RequestedInputs {
		inputs = append(inputs, input)
	}
	sort.Slice(inputs, func(i, j int) bool {
		if c := bytes.Compare(inputs[i].Txid[:], inputs[j].Txid[:]); c != 0 {
			return c < 0
		}
		return inputs[i].Index < inputs[j].Index
	})
	fetched := w.fetchDependencies(ctx, &here, inputs, needed.RequestedInputs)
	for i := range fetched {
		input := inputs[i]
		if fetched[i].skip {
			continue
		}
		if fetched[i].err != nil {
			return fmt.Errorf("error with dependency %s: %w", input.String(), fetched[i].err)
		}
		if err := w.process(ctx, fetched[i].node, &here); err != nil {
			return fmt.Errorf("dependency %s: %w", input.String(), err)
		}
	}
	return nil
}

type gaspFetched struct {
	node *gasp.Node
	err  error
	skip bool
}

// fetchDependencies requests a node's dependencies, at most
// gaspDependencyFetches at a time, and returns each one's reply or error in
// the order of inputs. An input the walk already holds is not requested. A
// reply is checked against the outpoint asked for, and its bytes are counted
// as it arrives, so a fan-in too large for the budget cancels the rest. The
// fetch that went over the budget supplies the item's error, and every other
// result is marked skipped: a cancelled fetch's own error (which carries the
// cancellation cause) is never the item's error, and the remote layer does
// not count it as a peer failure (its context is done).
func (w *gaspWalk) fetchDependencies(ctx context.Context, parent *transaction.Outpoint, inputs []transaction.Outpoint, requested map[transaction.Outpoint]*gasp.NodeResponseData) []gaspFetched {
	out := make([]gaspFetched, len(inputs))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(gaspDependencyFetches)
	var overMu sync.Mutex
	over := -1
	for i := range inputs {
		if _, ok := w.seen[inputs[i]]; ok {
			out[i].skip = true
			continue
		}
		group.Go(func() error {
			input := inputs[i]
			data := requested[input]
			node, err := requestGASPDependency(groupCtx, w.provider, w.root, parent, &input, data != nil && data.Metadata)
			if err == nil {
				// A reply for another output is refused here; the node cache
				// checks too, but the chain need not include it.
				err = checkGASPNodeOutpoint(node, &input)
			}
			if err == nil {
				if err = w.budget.addBytes(node); err != nil {
					err = w.tooLarge(err)
				}
			}
			out[i].node, out[i].err = node, err
			if err != nil && errors.Is(err, errGASPGraphTooLarge) && groupCtx.Err() == nil {
				// This fetch went over the budget itself, before any cancel.
				overMu.Lock()
				first := over < 0
				if first {
					over = i
				}
				overMu.Unlock()
				if first {
					return err
				}
			}
			return nil
		})
	}
	_ = group.Wait()
	if over >= 0 {
		for j := range out {
			if j != over {
				out[j].skip = true
			}
		}
	}
	return out
}

// requestGASPDependency asks for a dependency under the root's graph id. A
// peer that answers the root form with 404 (one that resolves only the parent
// form) is asked once more under the parent's. This is the one place that
// retry lives: rootGraphRemote, which used to do it, is no longer in the chain.
func requestGASPDependency(ctx context.Context, provider *gasp.GASP, root, parent, input *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	memo := gaspDependency4xxMemoFrom(ctx)
	peer := gaspDependencyPeerFrom(ctx)
	if err := memo.get(peer, *input); err != nil {
		return nil, err
	}
	node, err := provider.Remote.RequestNode(ctx, root, input, metadata)
	if err != nil && gaspHTTPStatus(err) == http.StatusNotFound && *parent != *root {
		node, err = provider.Remote.RequestNode(ctx, parent, input, metadata)
	}
	memo.remember(peer, *input, err)
	return node, err
}

// errGASPNodeMismatch marks a reply whose transaction is not the output asked
// for. It is the peer's reply to this item, so the item is skipped.
var errGASPNodeMismatch = errors.New("GASP node is not the output requested")

// checkGASPNodeOutpoint refuses a nil reply and one whose txid and output
// index are not the outpoint requested.
func checkGASPNodeOutpoint(node *gasp.Node, want *transaction.Outpoint) error {
	if node == nil {
		return errors.New("GASP node is nil")
	}
	txid, err := gaspNodeTxID(node.RawTx)
	if err != nil {
		return err
	}
	if got := (transaction.Outpoint{Txid: *txid, Index: node.OutputIndex}); got != *want {
		return fmt.Errorf("%w: asked for %s, served %s", errGASPNodeMismatch, want, got)
	}
	return nil
}

// gaspNodeTxID parses the transaction's id. The parse is guarded against a
// panic on a malformed reply (a go-sdk VarInt), as the pinned engine's is.
func gaspNodeTxID(rawTx string) (txid *chainhash.Hash, err error) {
	defer func() {
		if r := recover(); r != nil {
			txid, err = nil, gaspNodeParsingPanic(fmt.Sprintf("%T", r))
		}
	}()
	if len(rawTx) < 20 {
		return nil, fmt.Errorf("%w: %d characters (minimum 20)", gasp.ErrTransactionHexTooShort, len(rawTx))
	}
	if len(rawTx) > 200_000_000 {
		return nil, fmt.Errorf("%w: %d characters (maximum 200,000,000)", gasp.ErrTransactionHexTooLong, len(rawTx))
	}
	tx, err := gaspTransactionFromHex(rawTx)
	if err != nil {
		return nil, err
	}
	return tx.TxID(), nil
}

var gaspTransactionFromHex = transaction.NewTransactionFromHex

type gaspNodeParsingPanic string

func (p gaspNodeParsingPanic) Error() string {
	return gasp.ErrTransactionParsingPanic.Error() + ": " + string(p)
}

func (p gaspNodeParsingPanic) Unwrap() error { return gasp.ErrTransactionParsingPanic }
