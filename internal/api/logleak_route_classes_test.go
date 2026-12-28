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
	"/acknowledgeMessage":                      {},
	"/admin/":                                  {},
	"/devices":                                 {},
	"/feeds/create":                            {},
	"/feeds/delete":                            {},
	"/feeds/issue":                             {},
	"/feeds/list":                              {},
	"/feeds/members":                           {},
	"/feeds/post":                              {},
	"/feeds/posts":                             {},
	"/feeds/revoke":                            {},
	"/feeds/rotate":                            {},
	"/feeds/unpost":                            {},
	"/gateway/sites":                           {},
	"/gateway/sites/":                          {},
	"/listMessages":                            {},
	"/messages/home":                           {},
	"/messages/session":                        {},
	"/pools/create":                            {},
	"/pools/delete":                            {},
	"/pools/fallback":                          {},
	"/pools/list":                              {},
	"/pools/publish":                           {},
	"/pools/remove":                            {},
	"/queues/create":                           {},
	"/queues/list":                             {},
	"/queues/options":                          {},
	"/queues/revoke":                           {},
	"/queues/rotate":                           {},
	"/registerDevice":                          {},
	"/relay/q":                                 {},
	"/renew":                                   {},
	"/sendMessage":                             {},
	"/unregisterDevice":                        {},
	"/upload":                                  {},
	"DELETE /gateway/sites/{domain}":           {},
	"GET /data/subscribe":                      {},
	"GET /devices":                             {},
	"GET /f/{id}":                              {},
	"GET /messages/home":                       {},
	"GET /messages/subscribe":                  {},
	"POST /.well-known/auth":                   {},
	"POST /.well-known/bsv-channel/v1/close":   {},
	"POST /.well-known/bsv-channel/v1/fund":    {},
	"POST /.well-known/bsv-channel/v1/open":    {},
	"POST /.well-known/bsv-channel/v1/reissue": {},
	"POST /acknowledgeMessage":                 {},
	"POST /admin/adverts/revoke":               {},
	"POST /admin/channels/{id}/close":          {},
	"POST /admin/channels/{id}/return":         {},
	"POST /admin/storage/delete":               {},
	"POST /admin/storage/pull":                 {},
	"POST /admin/storage/upload":               {},
	"POST /admin/tx":                           {},
	"POST /admin/wallet/deposit":               {},
	"POST /admin/wallet/withdraw":              {},
	"POST /feeds/create":                       {},
	"POST /feeds/delete":                       {},
	"POST /feeds/issue":                        {},
	"POST /feeds/list":                         {},
	"POST /feeds/members":                      {},
	"POST /feeds/post":                         {},
	"POST /feeds/posts":                        {},
	"POST /feeds/revoke":                       {},
	"POST /feeds/rotate":                       {},
	"POST /feeds/unpost":                       {},
	"POST /gateway/sites":                      {},
	"POST /listMessages":                       {},
	"POST /messages/home":                      {},
	"POST /messages/session":                   {},
	"POST /overlay/deregister":                 {},
	"POST /overlay/register":                   {},
	"POST /pool/{id}/claim":                    {},
	"POST /pools/create":                       {},
	"POST /pools/delete":                       {},
	"POST /pools/fallback":                     {},
	"POST /pools/list":                         {},
	"POST /pools/publish":                      {},
	"POST /pools/remove":                       {},
	"POST /q/{id}":                             {},
	"POST /q/{id}/quote":                       {},
	"POST /queues/create":                      {},
	"POST /queues/list":                        {},
	"POST /queues/options":                     {},
	"POST /queues/revoke":                      {},
	"POST /queues/rotate":                      {},
	"POST /registerDevice":                     {},
	"POST /relay/q":                            {},
	"POST /renew":                              {},
	"POST /sendMessage":                        {},
	"POST /unregisterDevice":                   {},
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
	const want = "96972107a52c55f6aee25a0f264b8dfd5c8965cc497a73acb6de0eed165b0b85"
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
