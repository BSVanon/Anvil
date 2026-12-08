package v3engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// ErrGASPGraphTooCostly marks a graph whose BEEFs would take more bytes to
// rebuild than the node allows (overlay.gasp_max_graph_bytes). It is a refusal
// of the graph, not a failure of the peer or of this node.
var ErrGASPGraphTooCostly = errors.New("GASP graph is too large to rebuild")

const (
	// defaultGraphRebuildBytes is overlay.gasp_max_graph_bytes's default.
	defaultGraphRebuildBytes int64 = 32 << 20
	// maxPlanNodes bounds the closure bitsets (nodes squared over eight bytes).
	maxPlanNodes = 4096
)

// GASPStorageOption tunes NewGASPStorage.
type GASPStorageOption func(*submitFinallyGASPStorage)

// WithGASPGraphRebuildBytes sets the most bytes the anchor check and the
// finalizing step may rebuild for one graph (overlay.gasp_max_graph_bytes).
func WithGASPGraphRebuildBytes(limit int) GASPStorageOption {
	return func(s *submitFinallyGASPStorage) {
		if limit > 0 {
			s.rebuildBytes = int64(limit)
		}
	}
}

// graphPlan is a graph's nodes in a fixed submit order, ancestors first.
//
// The pinned storage (go-overlay-services v1.3.1, engine/gasp-storage.go:
// 449-485) hydrates each node's BEEF by a recursion that copies an unproven
// input's whole ancestry once per path, with no memo, and it walks children
// from a sync.Map in random order. A graph of 23 small transactions, each
// spending both outputs of the one before, makes that recursion exponential,
// and a plain chain of padded transactions makes it quadratic. Here a BEEF is
// built from a per-call memo (linear in the ancestry), the total bytes of all
// the BEEFs is bounded before any is built, and the order is a function of the
// graph alone.
type graphPlan struct {
	record *graphRecord
	order  []transaction.Outpoint
}

type graphShape struct {
	inputs []transaction.Outpoint
	proven bool
	size   int64
}

func outpointLess(a, b transaction.Outpoint) bool {
	if c := bytes.Compare(a.Txid[:], b.Txid[:]); c != 0 {
		return c < 0
	}
	return a.Index < b.Index
}

// newGraphPlan orders the record and checks its rebuild cost against
// maxBytes. A node whose input is not in the record is an error, as in the
// pinned hydration; the root must be present.
func newGraphPlan(ctx context.Context, record *graphRecord, root transaction.Outpoint, maxBytes int64) (*graphPlan, error) {
	if record == nil {
		return nil, engine.ErrMissingInput
	}
	if _, ok := record.nodes[root]; !ok {
		return nil, engine.ErrUnableToFindRootNodeInGraph
	}
	if len(record.nodes) > maxPlanNodes {
		return nil, fmt.Errorf("%w: %d nodes (limit %d)", ErrGASPGraphTooCostly, len(record.nodes), maxPlanNodes)
	}
	keys := make([]transaction.Outpoint, 0, len(record.nodes))
	for key := range record.nodes {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return outpointLess(keys[i], keys[j]) })
	index := make(map[transaction.Outpoint]int, len(keys))
	for i, key := range keys {
		index[key] = i
	}
	shapes := make([]graphShape, len(keys))
	for i, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node := record.nodes[key]
		shapes[i].size = int64(len(node.RawTx)) / 2
		if node.Proof != nil && *node.Proof != "" {
			shapes[i].proven = true
			shapes[i].size += int64(len(*node.Proof)) / 2
			continue
		}
		tx, err := transaction.NewTransactionFromHex(node.RawTx)
		if err != nil {
			return nil, err
		}
		for _, input := range tx.Inputs {
			source := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
			if _, ok := index[source]; !ok {
				return nil, engine.ErrRequiredInputNodeNotFoundInTempGraph
			}
			shapes[i].inputs = append(shapes[i].inputs, source)
		}
	}
	levels, err := graphLevels(ctx, keys, index, shapes)
	if err != nil {
		return nil, err
	}
	order := make([]int, len(keys))
	for i := range order {
		order[i] = i
	}
	// keys is sorted, so a stable sort on level leaves ties in outpoint order.
	sort.SliceStable(order, func(a, b int) bool { return levels[order[a]] < levels[order[b]] })
	if err := checkRebuildCost(ctx, order, index, shapes, maxBytes); err != nil {
		return nil, err
	}
	plan := &graphPlan{record: record, order: make([]transaction.Outpoint, len(order))}
	for i, at := range order {
		plan.order[i] = keys[at]
	}
	return plan, nil
}

// graphLevels is each node's depth above its deepest unproven ancestor: zero
// for a proven node or one without inputs, else one more than its inputs'.
func graphLevels(ctx context.Context, keys []transaction.Outpoint, index map[transaction.Outpoint]int, shapes []graphShape) ([]int, error) {
	levels := make([]int, len(keys))
	state := make([]byte, len(keys)) // 0 new, 1 in progress, 2 done
	var visit func(int) error
	visit = func(at int) error {
		switch state[at] {
		case 2:
			return nil
		case 1:
			return errors.New("GASP graph has a cycle")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		state[at] = 1
		for _, input := range shapes[at].inputs {
			source := index[input]
			if err := visit(source); err != nil {
				return err
			}
			levels[at] = max(levels[at], levels[source]+1)
		}
		state[at] = 2
		return nil
	}
	for at := range keys {
		if err := visit(at); err != nil {
			return nil, err
		}
	}
	return levels, nil
}

// checkRebuildCost sums, over every node, the bytes of its BEEF: the node and
// each distinct ancestor an unproven node reaches (a proven node stops at
// itself). The sum is exact for a DAG and saturates instead of overflowing. A
// graph over maxBytes is refused before anything is built.
func checkRebuildCost(ctx context.Context, order []int, index map[transaction.Outpoint]int, shapes []graphShape, maxBytes int64) error {
	words := (len(shapes) + 63) / 64
	closures := make([][]uint64, len(shapes))
	var total int64
	for _, at := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		set := make([]uint64, words)
		set[at/64] |= 1 << (at % 64)
		for _, input := range shapes[at].inputs {
			for w, bitsIn := range closures[index[input]] {
				set[w] |= bitsIn
			}
		}
		closures[at] = set
		var size int64
		for w, word := range set {
			for word != 0 {
				bit := bits.TrailingZeros64(word)
				word &= word - 1
				size = saturatingAdd(size, shapes[w*64+bit].size)
			}
		}
		total = saturatingAdd(total, size)
		if total > maxBytes {
			return fmt.Errorf("%w: its BEEFs need more than %d bytes", ErrGASPGraphTooCostly, maxBytes)
		}
	}
	return nil
}

func saturatingAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// beef builds the atomic BEEF of one node, with each unproven input's
// transaction taken from the graph once per call, however many paths reach it.
// A proven node stops the hydration at its own merkle path.
func (p *graphPlan) beef(ctx context.Context, at transaction.Outpoint) ([]byte, error) {
	memo := make(map[transaction.Outpoint]*transaction.Transaction)
	var build func(transaction.Outpoint) (*transaction.Transaction, error)
	build = func(key transaction.Outpoint) (*transaction.Transaction, error) {
		if tx, ok := memo[key]; ok {
			return tx, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node, ok := p.record.nodes[key]
		if !ok {
			return nil, engine.ErrRequiredInputNodeNotFoundInTempGraph
		}
		tx, err := transaction.NewTransactionFromHex(node.RawTx)
		if err != nil {
			return nil, err
		}
		if node.Proof != nil && *node.Proof != "" {
			if tx.MerklePath, err = transaction.NewMerklePathFromHex(*node.Proof); err != nil {
				return nil, err
			}
			memo[key] = tx
			return tx, nil
		}
		for _, input := range tx.Inputs {
			source := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
			if input.SourceTransaction, err = build(source); err != nil {
				return nil, err
			}
		}
		memo[key] = tx
		return tx, nil
	}
	tx, err := build(at)
	if err != nil {
		return nil, err
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	return beef.AtomicBytes(tx.TxID())
}
