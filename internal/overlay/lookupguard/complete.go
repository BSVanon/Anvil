package lookupguard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	WantCompleteHeader = "X-Overlay-Want-Complete"
	CompleteHeader     = "X-Overlay-Complete"
	TotalHeader        = "X-Overlay-Total"
)

var ErrIncomplete = &errclass.FixedClass{Class: "lookup_incomplete", Message: "lookup could not enumerate all matches"}

// ErrCompleteUnsupported selects the existing answer path for this request.
var ErrCompleteUnsupported = &errclass.FixedClass{Class: "lookup_complete_unsupported", Message: "complete enumeration is unavailable for this lookup"}

// CompleteService enumerates the eligible set in answer order. A successful
// enumeration returns its exact size and whether the selection was settled.
type CompleteService interface {
	LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error)
}

// WantsComplete distinguishes an absent header from an invalid opt-in.
func WantsComplete(r *http.Request) bool { return r.Header.Values(WantCompleteHeader) != nil }

func ValidComplete(r *http.Request) bool {
	values := r.Header.Values(WantCompleteHeader)
	if len(values) != 1 || values[0] != "1" {
		return false
	}
	for _, cursor := range r.Header.Values(CursorHeader) {
		if numericCursor(cursor) {
			return false
		}
	}
	return true
}

func numericCursor(value string) bool {
	if strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		value = value[1:]
	}
	return value != "" && strings.Trim(value, "0123456789") == ""
}

type fixedDiagnosticsKey struct{}

func WithFixedDiagnostics(ctx context.Context) context.Context {
	return context.WithValue(ctx, fixedDiagnosticsKey{}, true)
}

func FixedDiagnostics(ctx context.Context) bool {
	return ctx.Value(fixedDiagnosticsKey{}) == true
}

// Selection is the full indexed set. The wire encoder consumes hydrated
// outputs incrementally so it can budget the actual response format.
type Selection struct {
	formulas []lookup.LookupFormula
	total    int
	settled  bool
	limit    int64
	hydrator formulaHydrator
	Terminal PageCheck
}

func SelectComplete(ctx context.Context, eng *engine.Engine, question *lookup.LookupQuestion) (*Selection, error) {
	service, ok := eng.GetLookupService(question.Service)
	if !ok {
		return nil, engine.ErrUnknownTopic
	}
	all, ok := service.(CompleteService)
	if !ok {
		return nil, nil
	}
	formulas, total, settled, err := all.LookupAll(ctx, question)
	if errors.Is(err, ErrCompleteUnsupported) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil || total != len(formulas) {
		return nil, ErrIncomplete
	}
	// The users index needs a coverage proof before it can certify answers.
	settled = settled && question.Service != topics.UMPLookupServiceName
	limit := peerhygiene.MaxLookupResponseBytes
	if exact, ok := service.(interface {
		CompleteExact(*lookup.LookupQuestion) bool
	}); ok && exact.CompleteExact(question) {
		limit = routeguard.LookupAllowance
	}
	return &Selection{formulas: formulas, total: total, settled: settled, limit: limit,
		hydrator: newFormulaHydrator(HydrationFor(service)), Terminal: PageCheckFor(service)}, nil
}

func (s *Selection) Limit() int64 { return s.limit }

// WriteCompleteHeaders is called only with a fully prepared response.
func (s *Selection) WriteCompleteHeaders(w http.ResponseWriter, written int, encodingOK bool) {
	h := w.Header()
	complete := false
	if s != nil {
		h.Set(TotalHeader, strconv.Itoa(s.total))
		complete = s.settled && encodingOK && written == s.total
	}
	h.Set(CompleteHeader, strconv.FormatBool(complete))
}

func (s *Selection) Hydrate(ctx context.Context, eng *engine.Engine, take func(*lookup.OutputListItem, *transaction.Outpoint) bool) error {
	ctx = overlayctx.WithRequiredAncillaryBEEF(ctx)
	return s.hydrate(ctx, func(formula *lookup.LookupFormula) (*lookup.OutputListItem, error) {
		return s.hydrator.hydrateOne(ctx, eng, formula)
	}, take)
}

func (s *Selection) hydrate(ctx context.Context, load func(*lookup.LookupFormula) (*lookup.OutputListItem, error), take func(*lookup.OutputListItem, *transaction.Outpoint) bool) error {
	for i := range s.formulas[:min(len(s.formulas), peerhygiene.MaxLookupOutputs)] {
		if ctx.Err() != nil {
			return ErrIncomplete
		}
		formula := &s.formulas[i]
		if formula.Outpoint == nil {
			continue
		}
		item, err := load(formula)
		if err != nil || !resolvesTo(item, formula.Outpoint) {
			continue
		}
		if !take(item, formula.Outpoint) {
			break
		}
	}
	if ctx.Err() != nil {
		return ErrIncomplete
	}
	return nil
}

func resolvesTo(item *lookup.OutputListItem, selected *transaction.Outpoint) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if item == nil || item.OutputIndex != selected.Index {
		return false
	}
	tx, err := transaction.NewTransactionFromBEEF(item.Beef)
	return err == nil && tx != nil && *tx.TxID() == selected.Txid &&
		uint64(item.OutputIndex) < uint64(len(tx.Outputs)) && tx.Outputs[item.OutputIndex] != nil
}

// JSONPage budgets the encoded entries shared by both JSON output lists.
type JSONPage struct {
	Type    string            `json:"type"`
	Outputs []json.RawMessage `json:"outputs,omitempty"`
	size    int64
	limit   int64
}

const outputListFraming = int64(len(`{"type":"output-list","outputs":[]}`))

func NewJSONPage(limit int64) *JSONPage {
	return &JSONPage{Type: string(lookup.AnswerTypeOutputList), size: outputListFraming, limit: limit}
}

func (p *JSONPage) FitsAlone(n int) bool { return outputListFraming+int64(n) <= p.limit }

// Take skips an entry that cannot fit alone and stops at a full page.
func (p *JSONPage) Take(encoded []byte) bool {
	if !p.FitsAlone(len(encoded)) {
		return true
	}
	size := int64(len(encoded))
	if len(p.Outputs) != 0 {
		size++
	}
	if p.size+size > p.limit {
		return false
	}
	p.Outputs = append(p.Outputs, encoded)
	p.size += size
	return true
}

// TakeOutput records an outpoint only when its encoded entry fit this page.
func (p *JSONPage) TakeOutput(encoded []byte, op *transaction.Outpoint, check PageCheck, points *[]transaction.Outpoint) bool {
	before := len(p.Outputs)
	more := p.Take(encoded)
	if check != nil && len(p.Outputs) > before {
		*points = append(*points, *op)
	}
	return more
}

// FitsLegacyJSON applies the shim's existing intermediate limit for exact
// lookups, which retain their legacy response behavior.
func FitsLegacyJSON(item *lookup.OutputListItem) bool { return newOutputPage(true).fits(item) }

// WarnLookup preserves legacy diagnostics and emits fixed text for opt-in.
func WarnLookup(ctx context.Context, message string, details ...any) {
	if FixedDiagnostics(ctx) {
		slog.Warn(message)
		return
	}
	slog.Warn(message, details...)
}
