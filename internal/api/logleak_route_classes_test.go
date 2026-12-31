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
	"/.well-known/auth":                        {},
	"/.well-known/bsv-channel/v1/close":        {},
	"/.well-known/bsv-channel/v1/fund":         {},
	"/.well-known/bsv-channel/v1/open":         {},
	"/.well-known/bsv-channel/v1/reissue":      {},
	"/admin/":                                  {},
	"/gateway/sites":                           {},
	"/gateway/sites/":                          {},
	"/renew":                                   {},
	"/upload":                                  {},
	"DELETE /gateway/sites/{domain}":           {},
	"GET /data/subscribe":                      {},
	"POST /.well-known/auth":                   {},
	"POST /.well-known/bsv-channel/v1/close":   {},
	"POST /.well-known/bsv-channel/v1/fund":    {},
	"POST /.well-known/bsv-channel/v1/open":    {},
	"POST /.well-known/bsv-channel/v1/reissue": {},
	"POST /admin/adverts/revoke":               {},
	"POST /admin/channels/{id}/close":          {},
	"POST /admin/channels/{id}/return":         {},
	"POST /admin/storage/delete":               {},
	"POST /admin/storage/pull":                 {},
	"POST /admin/storage/upload":               {},
	"POST /admin/tx":                           {},
	"POST /admin/wallet/deposit":               {},
	"POST /admin/wallet/withdraw":              {},
	"POST /gateway/sites":                      {},
	"POST /overlay/deregister":                 {},
	"POST /overlay/register":                   {},
	"POST /renew":                              {},
	"POST /upload":                             {},
	"POST /wallet/create-action":               {},
	"POST /wallet/internalize":                 {},
	"POST /wallet/invoice":                     {},
	"POST /wallet/scan":                        {},
	"POST /wallet/send":                        {},
	"POST /wallet/sign-action":                 {},
	"PUT /admin/tx/{txid}":                     {},
	"PUT /put":                                 {},
}

func TestLogLeakCoveragePendingFrozen(t *testing.T) {
	// Pin the exact sorted keys, independently of the route table and latest
	// counters. Removing a key requires updating this seal after its probe lands.
	const want = "50c3dcfc3ab1b167c9c709da78d1b19b6ac5331fe83a488d2d11b52265cd51bf"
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
