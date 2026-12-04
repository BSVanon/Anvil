package api

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
)

func poolCounter(name string) uint64 {
	return counters.Default.Operator().Families[name].Total
}

func TestPoolCountersAndServiceListing(t *testing.T) {
	q := newPoolRig(t, capbox.Options{PoolMaxItems: 77, PoolMaxItemBytes: 4096})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	publishedBefore, singleBefore, fallbackBefore := poolCounter("pool_items_published"), poolCounter("pool_single_use_claims"), poolCounter("pool_fallback_claims")
	refusedBefore := poolCounter("pool_claims_refused")

	q.publish(t, owner, pool, "a", "b", "c")
	q.setFallback(t, owner, pool, "shared")
	_, secret := q.create(t, owner, nil)
	q.claim(t, pool, secret)
	q.claim(t, pool, secret)
	q.claim(t, pool, "")
	q.claim(t, "nope", "")

	if got := poolCounter("pool_items_published") - publishedBefore; got != 3 {
		t.Fatalf("pool_items_published grew by %d, want 3", got)
	}
	if got := poolCounter("pool_single_use_claims") - singleBefore; got != 2 {
		t.Fatalf("pool_single_use_claims grew by %d, want 2", got)
	}
	if got := poolCounter("pool_fallback_claims") - fallbackBefore; got != 1 {
		t.Fatalf("pool_fallback_claims grew by %d, want 1", got)
	}
	if got := poolCounter("pool_claims_refused") - refusedBefore; got != 1 {
		t.Fatalf("pool_claims_refused grew by %d, want 1", got)
	}
	families := counters.Default.Operator().Families
	for _, name := range []string{"pool_items_published", "pool_single_use_claims", "pool_fallback_claims"} {
		if !families[name].Public {
			t.Errorf("%s is not public", name)
		}
	}
	if families["pool_claims_refused"].Public {
		t.Error("pool_claims_refused is public")
	}

	entry := manifestServices(t, q.srv)["claim_pools"]
	if entry["enabled"] != true || entry["access"] != "POST /pool/{id}/claim" ||
		entry["max_items_per_pool"] != float64(77) || entry["max_item_bytes"] != float64(4096) {
		t.Fatalf("claim_pools listing = %v", entry)
	}
	for key := range entry {
		if strings.Contains(key, "pool_id") || strings.Contains(key, "owner") && key != "owner_routes" {
			t.Errorf("listing carries %q", key)
		}
	}
	q.srv.SetQueues(nil)
	if entry := manifestServices(t, q.srv)["claim_pools"]; entry["enabled"] != false {
		t.Fatalf("claim_pools listing with the store off = %v", entry)
	}
}

// A claim, served or refused, leaves no capability, item or client address
// in a log line, whatever the log level.
func TestPoolClaimsLogNothingAboutTheClaim(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	q := newQueueRig(t, capbox.Options{}, func(s *Server) { s.logger = logger })

	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.publish(t, owner, pool, "secret-item-content-1", "secret-item-content-2")
	q.setFallback(t, owner, pool, "secret-fallback-content")
	_, secret := q.create(t, owner, nil)
	q.claim(t, pool, secret)
	q.claim(t, pool, "")
	q.claim(t, pool, strings.Repeat("0", 64))
	q.claim(t, "nope", secret)

	logged := string(logs.Bytes())
	for _, leak := range []string{
		secret, "secret-item-content", "secret-fallback-content", b64("secret-item-content-1"), "127.0.0.1", "[::1]",
		"/pool/" + pool,
	} {
		if strings.Contains(logged, leak) {
			t.Fatalf("a log line carries %q:\n%s", leak, logged)
		}
	}
}

func TestPoolClaimRouteRefusesAGet(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	req, err := http.NewRequest(http.MethodGet, q.ts.URL+"/pool/"+strings.Repeat("ab", capbox.IDBytes)+"/claim", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := q.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("GET on the claim route = %d", resp.StatusCode)
	}
}
