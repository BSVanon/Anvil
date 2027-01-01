package lookupguard

import (
	"context"
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// HydrationFilter optionally confines a service's formulas to one topic and
// to unspent outputs. An empty topic and false preserve the default lookup.
type HydrationFilter interface {
	LookupHydration() (topic string, unspentOnly bool)
}

func HydrationFor(service engine.LookupService) (string, bool) {
	if filter, ok := service.(HydrationFilter); ok {
		return filter.LookupHydration()
	}
	return "", false
}

// PageCheck returns one keep decision per outpoint using a single read view.
// It is also called for an empty page so a closed serving latch fails the answer.
type PageCheck func(context.Context, []transaction.Outpoint) ([]bool, error)

func PageCheckFor(service engine.LookupService) PageCheck {
	if checker, ok := service.(interface{ LookupPageCheck() PageCheck }); ok {
		return checker.LookupPageCheck()
	}
	return nil
}

// Mask checks a page before encoding. A nil mask keeps the page as it stands.
func (check PageCheck) Mask(ctx context.Context, points []transaction.Outpoint) ([]bool, error) {
	if check == nil {
		return nil, nil
	}
	keep, err := check(ctx, points)
	if err == nil && len(keep) != len(points) {
		return nil, ErrLookupEncoding
	}
	return keep, err
}

func KeepPage[T any](entries []T, keep []bool) []T {
	if keep == nil || len(entries) == 0 {
		return entries
	}
	out := entries[:0]
	for i, entry := range entries {
		if keep[i] {
			out = append(out, entry)
		}
	}
	clear(entries[len(out):])
	return out
}

var ErrGuardedLookupRequired = publicerr.NewCoded("guarded_lookup_required", http.StatusBadRequest, "lookup requires guarded serving")

// GuardedSelection reports whether lookupguard is executing the service's
// selection. The raw engine cannot perform the declared wire checks.
func GuardedSelection(ctx context.Context) bool {
	_, ok := ctx.Value(stateKey{}).(*queryState)
	return ok
}

// CheckPage filters the already budgeted output list and keeps its absolute
// positions and pagination boundaries.
func (r *Result) CheckPage(ctx context.Context) error {
	if r.Terminal == nil {
		return nil
	}
	points := make([]transaction.Outpoint, 0, len(r.Answer.Outputs))
	for _, item := range r.Answer.Outputs {
		op, err := outputPoint(item)
		if err != nil {
			return err
		}
		points = append(points, op)
	}
	keep, err := r.Terminal.Mask(ctx, points)
	if err != nil {
		return err
	}
	r.Answer.Outputs = KeepPage(r.Answer.Outputs, keep)
	r.Positions = KeepPage(r.Positions, keep)
	return nil
}

func outputPoint(item *lookup.OutputListItem) (op transaction.Outpoint, err error) {
	defer func() {
		if recover() != nil {
			err = ErrLookupEncoding
		}
	}()
	if item == nil {
		return op, ErrLookupEncoding
	}
	tx, err := transaction.NewTransactionFromBEEF(item.Beef)
	if err != nil {
		return op, ErrLookupEncoding
	}
	return transaction.Outpoint{Txid: *tx.TxID(), Index: item.OutputIndex}, nil
}

type formulaHydrator struct {
	topic *string
	spent *bool
}

func newFormulaHydrator(topic string, unspentOnly bool) formulaHydrator {
	var h formulaHydrator
	if topic != "" {
		h.topic = &topic
	}
	if unspentOnly {
		unspent := false
		h.spent = &unspent
	}
	return h
}

func (h formulaHydrator) find(ctx context.Context, store engine.Storage, op *transaction.Outpoint, includeBEEF bool) (*engine.Output, error) {
	if op == nil && (h.topic != nil || h.spent != nil) {
		return nil, nil
	}
	output, err := store.FindOutput(ctx, op, h.topic, h.spent, includeBEEF)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	if err != nil || output == nil {
		return nil, err
	}
	if (h.topic != nil || h.spent != nil) && output.Outpoint != *op ||
		h.topic != nil && output.Topic != *h.topic ||
		h.spent != nil && output.Spent != *h.spent {
		return nil, nil
	}
	return output, nil
}

func (h formulaHydrator) hydrateOne(ctx context.Context, eng *engine.Engine, formula *lookup.LookupFormula) (*lookup.OutputListItem, error) {
	output, err := h.find(ctx, eng.Storage, formula.Outpoint, true)
	if err != nil || output == nil || output.Beef == nil {
		return nil, err
	}
	if err := eng.Storage.LoadAncillaryBeef(ctx, output); err != nil {
		return nil, err
	}
	hydrated, err := eng.GetUTXOHistory(ctx, output, formula.History, 0)
	if err != nil || hydrated == nil || hydrated.Beef == nil {
		return nil, err
	}
	beef, err := hydrated.Beef.AtomicBytes(&hydrated.Outpoint.Txid)
	if err != nil {
		return nil, err
	}
	return &lookup.OutputListItem{Beef: beef, OutputIndex: hydrated.Outpoint.Index}, nil
}
