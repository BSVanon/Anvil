package v3engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sort"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func prepareAggregate(answer *lookup.LookupAnswer, limit int64) (preparedLookup, error) {
	if answer == nil || answer.Type == lookup.AnswerTypeFreeform {
		return preparedLookup{}, errors.New("answer cannot be aggregated")
	}
	items := filterAggregateOutputs(answer.Outputs, true)
	body, err := aggregateOutputs(items)
	if err != nil {
		slog.Warn("lookup: aggregate failed, answering with per-output BEEF")
		return prepareAggregateFallback(items, limit)
	}
	if int64(len(body)) > limit {
		return preparedLookup{}, errors.New("aggregate exceeds lookup allowance")
	}
	return preparedLookup{body: body, mediaType: "application/octet-stream"}, nil
}

func binaryLookup(body []byte, items []answerOutput) preparedLookup {
	written, decoded := countBinaryLookup(body, items)
	return preparedLookup{body: body, mediaType: "application/octet-stream", written: written, encodingOK: decoded && written == len(items)}
}

func writeAggregateEntry(header *bytes.Buffer, out answerOutput) {
	// Emit the txid in DISPLAY (big-endian) byte order. The canonical
	// writer (OverlayExpress.ts) writes `tx.id()` — @bsv/sdk display
	// order — and BOTH canonical readers (@bsv/sdk LookupResolver and
	// go-sdk's facilitator) hex-encode these 32 bytes and then find the
	// tx in the BEEF by that hex; BEEF is indexed by the DISPLAY txid.
	// go-sdk's chainhash.Hash stores the internal (reversed) order, so we
	// reverse it here. Emitting internal order made every @bsv/sdk
	// LookupResolver throw "<txid> does not exist in this Beef" (reported
	// by a canonical-client integrator), a false-empty for a real hit.
	for i := len(out.txid) - 1; i >= 0; i-- {
		header.WriteByte(out.txid[i])
	}
	writeVarInt(header, uint64(out.item.OutputIndex))
	// Context is a TS-only extension; Go canonical writes 0.
	writeVarInt(header, 0)

}

// countBinaryLookup checks the ordered table against the selected outpoints
// and checks that the serialized, merged BEEF actually supplies each output.
func countBinaryLookup(body []byte, items []answerOutput) (written int, decoded bool) {
	defer func() {
		if recover() != nil {
			written, decoded = 0, false
		}
	}()
	n, width, err := readVarInt(body)
	if err != nil || n != uint64(len(items)) {
		return 0, false
	}
	rest := body[width:]
	for _, selected := range items {
		if len(rest) < len(selected.txid) {
			return 0, false
		}
		for i, b := range selected.txid {
			if rest[len(selected.txid)-1-i] != b {
				return 0, false
			}
		}
		rest = rest[len(selected.txid):]
		index, width, err := readVarInt(rest)
		if err != nil || index != uint64(selected.item.OutputIndex) {
			return 0, false
		}
		rest = rest[width:]
		if len(rest) == 0 || rest[0] != 0 { // This encoder writes empty context.
			return 0, false
		}
		rest = rest[1:]
	}
	beef, err := transaction.NewBeefFromBytes(rest)
	if err != nil {
		return 0, false
	}
	for _, selected := range items {
		tx := beef.FindTransactionByHash(&selected.txid)
		index := selected.item.OutputIndex
		if tx != nil && uint64(index) < uint64(len(tx.Outputs)) && tx.Outputs[index] != nil {
			written++
		}
	}
	return written, true
}

func prepareCompleteAggregate(ctx context.Context, eng *engine.Engine, selection *lookupguard.Selection) (preparedLookup, error) {
	page := aggregatePage{limit: selection.Limit()}
	fallback := newFallbackPage(page.limit)
	err := selection.Hydrate(ctx, eng, func(item *lookup.OutputListItem, op *transaction.Outpoint) bool {
		txid, err := subjectTxid(item.Beef)
		if err != nil || *txid != op.Txid {
			slog.Warn("lookup: skipping an unusable aggregate output")
			return true
		}
		output := answerOutput{item: item, txid: *txid}
		fallback.take(output)
		if page.failed {
			return !fallback.full
		}
		if !page.add(output) {
			return false
		}
		return !page.failed || !fallback.full
	})
	if err != nil {
		return preparedLookup{}, err
	}
	if !page.failed && (len(page.pending) != 0 || page.beef == nil) {
		page.flush()
	}
	if page.failed {
		slog.Warn("lookup: aggregate failed, answering with per-output BEEF")
		items, err := checkAggregatePage(ctx, selection.Terminal, fallback.items)
		if err != nil {
			return preparedLookup{}, err
		}
		return prepareAggregateFallback(items, page.limit)
	}

	if selection.Terminal != nil {
		count := len(page.outputs)
		page.outputs, err = checkAggregatePage(ctx, selection.Terminal, page.outputs)
		if err != nil {
			return preparedLookup{}, err
		}
		if len(page.outputs) != count {
			return rebuildCompleteAggregate(page.beef, page.outputs, page.limit)
		}
	}

	body := bytes.NewBuffer(make([]byte, 0, len(page.beef)+page.table.Len()+9))
	writeVarInt(body, uint64(len(page.outputs)))
	body.Write(page.table.Bytes())
	body.Write(page.beef)
	return binaryLookup(body.Bytes(), page.outputs), nil
}

func checkAggregatePage(ctx context.Context, check lookupguard.PageCheck, items []answerOutput) ([]answerOutput, error) {
	if check == nil {
		return items, nil
	}
	points := make([]transaction.Outpoint, len(items))
	for i, out := range items {
		points[i] = transaction.Outpoint{Txid: out.txid, Index: out.item.OutputIndex}
	}
	keep, err := check.Mask(ctx, points)
	if err != nil {
		return nil, err
	}
	return lookupguard.KeepPage(items, keep), nil
}

// Rebuild from the retained subjects and their ancestry so dropped entries do
// not remain in the aggregate as unrelated transactions.
func rebuildCompleteAggregate(previous []byte, items []answerOutput, limit int64) (preparedLookup, error) {
	beef, err := transaction.NewBeefFromBytes(previous)
	if err != nil {
		return preparedLookup{}, err
	}
	merged := transaction.NewBeef()
	header := new(bytes.Buffer)
	writeVarInt(header, uint64(len(items)))
	for _, item := range items {
		writeAggregateEntry(header, item)
		atomic, err := beef.AtomicBytes(&item.txid)
		if err != nil {
			return preparedLookup{}, err
		}
		if err := mergeOutputBEEF(merged, atomic); err != nil {
			return preparedLookup{}, err
		}
	}
	encoded, err := aggregatedBytes(merged)
	if err != nil {
		return preparedLookup{}, err
	}
	if int64(header.Len()+len(encoded)) > limit {
		return preparedLookup{}, lookupguard.ErrLookupEncoding
	}
	header.Write(encoded)
	return binaryLookup(header.Bytes(), items), nil
}

// aggregatePage retains an encoded prefix and one batch of per-output BEEFs.
// A candidate's ancestry may overlap that of earlier outputs. The exact
// merged size drives the wire limit, even when the batch's raw bytes are large.
type aggregatePage struct {
	limit        int64
	beef         []byte
	table        bytes.Buffer
	outputs      []answerOutput
	pending      []answerOutput
	pendingBytes int64
	failed       bool
}

func (p *aggregatePage) add(out answerOutput) bool {
	n := int64(len(out.item.Beef))
	if n >= p.limit-64 {
		alone, err := buildAggregate([]answerOutput{out})
		if err != nil {
			p.failed = true
			return true
		}
		if int64(len(alone)) > p.limit {
			return true
		}
	}
	p.pending = append(p.pending, out)
	p.pendingBytes += n + 34
	if p.pendingBytes < p.limit/4 {
		return true
	}
	return p.flush()
}

func (p *aggregatePage) flush() bool {
	n := len(p.pending)
	beef, fits := p.try(n)
	if !fits && !p.failed {
		n = sort.Search(n, func(i int) bool {
			_, fits := p.try(i + 1)
			return p.failed || !fits
		})
		beef, _ = p.try(n)
	}
	if p.failed {
		return true
	}
	p.beef = beef
	for _, out := range p.pending[:n] {
		writeAggregateEntry(&p.table, out)
		// The merged BEEF owns the transaction bytes now.
		p.outputs = append(p.outputs, answerOutput{item: &lookup.OutputListItem{OutputIndex: out.item.OutputIndex}, txid: out.txid})
	}
	full := n < len(p.pending)
	p.pending = nil
	p.pendingBytes = 0
	return !full
}

func (p *aggregatePage) try(n int) ([]byte, bool) {
	if p.failed {
		return nil, false
	}
	merged := transaction.NewBeef()
	if p.beef != nil {
		var err error
		merged, err = transaction.NewBeefFromBytes(p.beef)
		if err != nil {
			p.failed = true
			return nil, false
		}
	}
	var table bytes.Buffer
	writeVarInt(&table, uint64(len(p.outputs)+n))
	for _, out := range p.pending[:n] {
		writeAggregateEntry(&table, out)
		if err := mergeOutputBEEF(merged, out.item.Beef); err != nil {
			p.failed = true
			return nil, false
		}
	}
	beef, err := aggregatedBytes(merged)
	p.failed = err != nil
	return beef, !p.failed && int64(len(beef)+p.table.Len()+table.Len()) <= p.limit
}

type fallbackPage struct {
	items   []answerOutput
	size    int64
	framing int64
	limit   int64
	full    bool
}

func newFallbackPage(limit int64) *fallbackPage {
	framing := perOutputAnswerSize(nil)
	return &fallbackPage{limit: limit, framing: framing, size: framing}
}

func (p *fallbackPage) take(item answerOutput) {
	if p.full {
		return
	}
	alone := perOutputAnswerSize([]answerOutput{item})
	if alone > p.limit {
		return
	}
	next := p.size + alone - p.framing
	if len(p.items) > 0 {
		next++
	}
	if next > p.limit {
		p.full = true
		return
	}
	p.items = append(p.items, item)
	p.size = next
}

func prepareAggregateFallback(items []answerOutput, limit int64) (preparedLookup, error) {
	if perOutputAnswerSize(items) > limit {
		return preparedLookup{}, errors.New("aggregate fallback exceeds lookup allowance")
	}
	var body bytes.Buffer
	err := encodePerOutputAnswer(&body, items)
	return preparedLookup{body: body.Bytes(), mediaType: "application/json", written: len(items)}, err
}
