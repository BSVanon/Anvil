package legacyshim_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

// The legacy /overlay/query route counts an answered lookup once, and a
// refused one not at all.
func TestLegacyQueryCountsWhenAnswered(t *testing.T) {
	url := newShimServer(t)
	total := func() uint64 { return counters.Default.Operator().Families[counters.LookupsAnswered].Total }
	ask := func(body string) (int, uint64) {
		before := total()
		resp, err := http.Post(url+"/overlay/query", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, total() - before
	}
	if code, got := ask(`{"service":"` + topics.UHRPLookupServiceName + `","query":{"content_hash":"6666666666666666666666666666666666666666666666666666666666666666"}}`); code != http.StatusOK || got != 1 {
		t.Fatalf("answered lookup: status %d counted %d, want 200 and 1", code, got)
	}
	if code, got := ask(`{"service":"ls_not_registered","query":{}}`); code == http.StatusOK || got != 0 {
		t.Fatalf("refused lookup: status %d counted %d, want a refusal and 0", code, got)
	}
}
