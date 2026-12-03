package legacyshim_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

// Through the real shim, engine and storage: the first submit of a
// transaction counts once, its resubmit counts nothing.
func TestLegacySubmitCountsFirstAdmissionOnly(t *testing.T) {
	url := newShimServer(t)
	beef := buildUHRPAtomicBEEF(t, "5555555555555555555555555555555555555555555555555555555555555555")
	body, _ := json.Marshal(map[string]any{"beef": beef, "topics": []string{topics.UHRPTopicName}})
	total := func() uint64 { return counters.Default.Operator().Families[counters.OverlaySubmits].Total }

	for attempt, want := range []uint64{1, 0} {
		before := total()
		resp, err := http.Post(url+"/overlay/submit", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d = %d %s", attempt+1, resp.StatusCode, raw)
		}
		if got := total() - before; got != want {
			t.Fatalf("attempt %d counted %d submits, want %d", attempt+1, got, want)
		}
	}
}
