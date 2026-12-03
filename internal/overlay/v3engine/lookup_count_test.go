package v3engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"

	"github.com/BSVanon/Anvil/internal/counters"
)

func lookupsNow() uint64 {
	return counters.Default.Operator().Families[counters.LookupsAnswered].Total
}

// Each answered lookup counts once, on the plain path and on the aggregated
// one; a refused lookup (unknown service) counts nothing.
func TestLookupsCountWhenAnswered(t *testing.T) {
	eng, _ := newTestEngine(t)
	eng.RegisterLookupService("ls_count_probe", fixedAnswerLookup{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{}}})
	handlers := NewHandlers(eng)
	ask := func(service, aggregation string) (int, uint64) {
		before := lookupsNow()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/lookup", strings.NewReader(`{"service":"`+service+`","query":{}}`))
		req.Header.Set("Content-Type", "application/json")
		if aggregation != "" {
			req.Header.Set("x-aggregation", aggregation)
		}
		handlers.Lookup(rec, req)
		return rec.Code, lookupsNow() - before
	}
	if code, got := ask("ls_count_probe", ""); code != http.StatusOK || got != 1 {
		t.Fatalf("plain lookup: status %d counted %d, want 200 and 1", code, got)
	}
	if code, got := ask("ls_count_probe", "yes"); code != http.StatusOK || got != 1 {
		t.Fatalf("aggregated lookup: status %d counted %d, want 200 and 1", code, got)
	}
	if code, got := ask("ls_not_registered", ""); code == http.StatusOK || got != 0 {
		t.Fatalf("unknown service: status %d counted %d, want a refusal and 0", code, got)
	}
}
