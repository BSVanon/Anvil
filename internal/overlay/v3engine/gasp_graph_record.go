package v3engine

import (
	"sync"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// graphRecord is the nodes appended under one graph id.
type graphRecord struct {
	nodes map[transaction.Outpoint]*gasp.Node
}

// graphRecords keeps one record per graph, beside the pinned storage's own
// temp store. The pinned ValidateGraphAnchor (go-overlay-services v1.3.1,
// engine/gasp-storage.go:310-371) takes a transaction's previous coins only
// from outputs this node holds. go-overlay-services v1.3.10 (gasp-storage.go:
// 383-390) also counts the coins inside the graph: an ancestor the topic
// admits earlier in the same graph is a previous coin for the descendant. A
// graph is now walked from its root only (a dependency is not completed first,
// so a topical ancestor is not yet held when the root is checked), so the
// anchor check needs that rule. It is kept here because the pinned temp store
// is private.
type graphRecords struct {
	mu     sync.Mutex
	graphs map[transaction.Outpoint]*graphRecord
}

func newGraphRecords() *graphRecords {
	return &graphRecords{graphs: make(map[transaction.Outpoint]*graphRecord)}
}

func (g *graphRecords) add(node *gasp.Node) {
	if g == nil || node == nil || node.GraphID == nil {
		return
	}
	tx, err := transaction.NewTransactionFromHex(node.RawTx)
	if err != nil {
		return
	}
	here := transaction.Outpoint{Txid: *tx.TxID(), Index: node.OutputIndex}
	g.mu.Lock()
	defer g.mu.Unlock()
	record := g.graphs[*node.GraphID]
	if record == nil {
		record = &graphRecord{nodes: make(map[transaction.Outpoint]*gasp.Node)}
		g.graphs[*node.GraphID] = record
	}
	if _, ok := record.nodes[here]; !ok {
		record.nodes[here] = node
	}
}

func (g *graphRecords) forget(graphID *transaction.Outpoint) {
	if g == nil || graphID == nil {
		return
	}
	g.mu.Lock()
	delete(g.graphs, *graphID)
	g.mu.Unlock()
}

// snapshot returns a copy of a graph's record, or nil.
func (g *graphRecords) snapshot(graphID *transaction.Outpoint) *graphRecord {
	if g == nil || graphID == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	record := g.graphs[*graphID]
	if record == nil {
		return nil
	}
	copied := &graphRecord{nodes: make(map[transaction.Outpoint]*gasp.Node, len(record.nodes))}
	for key, node := range record.nodes {
		copied.nodes[key] = node
	}
	return copied
}
