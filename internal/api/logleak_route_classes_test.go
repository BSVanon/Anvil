package api

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
)

// G2c owns the remaining upstream coverage. Remove a pattern when its
// counted success probe lands. G2c requires this list to be empty.
var logLeakCoveragePending = map[string]struct{}{
	"/admin/":                        {},
	"/gateway/sites":                 {},
	"/gateway/sites/":                {},
	"DELETE /gateway/sites/{domain}": {},
	"POST /admin/adverts/revoke":     {},
	"POST /admin/tx":                 {},
	"POST /gateway/sites":            {},
	"POST /overlay/deregister":       {},
	"POST /overlay/register":         {},
	"PUT /admin/tx/{txid}":           {},
}

func TestLogLeakCoveragePendingFrozen(t *testing.T) {
	// Pin the exact sorted keys, independently of the route table and latest
	// counters. Removing a key requires updating this seal after its probe lands.
	const want = "fe0d3ec8c9f667fa2b3ce9f1f66985e825d6ebe33253caef76639afe9ef76cda"
	keys := slices.Sorted(maps.Keys(logLeakCoveragePending))
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(keys, "\n")))); got != want {
		t.Errorf("G2c coverage-pending key set changed: got %s, want %s", got, want)
	}
}

func checkLogLeakRouteClasses(t *testing.T, covered map[string]bool) {
	t.Helper()
	counts := make(map[testlog.RouteClass]int)
	for _, pattern := range slices.Sorted(maps.Keys(logLeakRoutes)) {
		row := logLeakRoutes[pattern]
		counts[row.class]++
		counted := covered[pattern]
		_, pending := logLeakCoveragePending[pattern]
		if row.class == testlog.Upstream && !counted && !pending {
			t.Errorf("missing coverage-pending row: %s has no counted success", pattern)
		}
		if pending && (row.class != testlog.Upstream || counted) {
			t.Errorf("stale coverage-pending row: %s no longer lacks an upstream success probe", pattern)
		}
		if err := testlog.CheckRouteClass(pattern, row.class, row.localStore, counted || pending); err != nil {
			t.Error(err)
		}
	}
	for _, pattern := range slices.Sorted(maps.Keys(logLeakCoveragePending)) {
		if _, registered := logLeakRoutes[pattern]; !registered {
			t.Errorf("stale coverage-pending row: %s is absent from the route table", pattern)
		}
	}
	t.Logf("G2c coverage pending: %d", len(logLeakCoveragePending))
	t.Logf("API and admin: %d no_input, %d local, %d upstream", counts[testlog.NoInput], counts[testlog.Local], counts[testlog.Upstream])
}
