package api

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func TestPoolOwnerRoutesRoundTrip(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	ids := q.publish(t, owner, pool, "alpha", "beta", "gamma")
	q.setFallback(t, owner, pool, "reusable")

	out, code := q.poolCall(t, owner, "list", nil)
	pools, _ := out["pools"].([]any)
	if code != http.StatusOK || len(pools) != 1 {
		t.Fatalf("pools/list = %d %v", code, out)
	}
	first := pools[0].(map[string]any)
	if first["id"] != pool || first["items"] != float64(3) || first["has_fallback"] != true {
		t.Fatalf("pool view = %v", first)
	}

	out, code = q.poolCall(t, owner, "list", map[string]any{"pool": pool})
	detail, _ := out["pool"].(map[string]any)
	listed, _ := detail["item_ids"].([]any)
	if code != http.StatusOK || len(listed) != 3 {
		t.Fatalf("pools/list one pool = %d %v", code, out)
	}
	for _, v := range []string{"alpha", "beta", "gamma", "reusable"} {
		if strings.Contains(fmt.Sprint(out), v) || strings.Contains(fmt.Sprint(out), b64(v)) {
			t.Fatalf("list answer carries item content %q: %v", v, out)
		}
	}

	if out, code = q.poolCall(t, owner, "remove", map[string]any{"pool": pool, "item": ids[0]}); code != http.StatusOK {
		t.Fatalf("pools/remove = %d %v", code, out)
	}
	if out, code = q.poolCall(t, owner, "remove", map[string]any{"pool": pool, "item": ids[0]}); code != http.StatusNotFound {
		t.Fatalf("pools/remove twice = %d %v", code, out)
	}
	if out, code = q.poolCall(t, owner, "fallback", map[string]any{"pool": pool, "clear": true}); code != http.StatusOK {
		t.Fatalf("pools/fallback clear = %d %v", code, out)
	}
	for _, bad := range []map[string]any{
		{"pool": pool},
		{"pool": pool, "item": b64("x"), "clear": true},
		{"pool": pool, "item": "!!not base64!!"},
		{"pool": pool, "item": ""},
	} {
		if out, code = q.poolCall(t, owner, "fallback", bad); code != http.StatusBadRequest {
			t.Fatalf("pools/fallback %v = %d %v", bad, code, out)
		}
	}
	if out, code = q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64("ok"), ""}}); code != http.StatusBadRequest {
		t.Fatalf("publish with an empty item = %d %v", code, out)
	}
	if out, code = q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{}}); code != http.StatusBadRequest {
		t.Fatalf("publish with no items = %d %v", code, out)
	}
	if out, code = q.poolCall(t, owner, "create", map[string]any{"surprise": 1}); code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %v", code, out)
	}
	if out, code = q.poolCall(t, owner, "delete", map[string]any{"pool": pool}); code != http.StatusOK {
		t.Fatalf("pools/delete = %d %v", code, out)
	}
	if a := q.claim(t, pool, ""); a.code != http.StatusNotFound || string(a.body) != poolRefusedBody {
		t.Fatalf("claim on a deleted pool = %d %s", a.code, a.body)
	}
}

func TestPoolOnlyTheOwnerCanPublishOrDelete(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	_, _, stranger := newKeyWallet(t)
	pool := q.newPool(t, owner)
	ids := q.publish(t, owner, pool, "alpha")

	for route, payload := range map[string]map[string]any{
		"publish":  {"pool": pool, "items": []string{b64("evil")}},
		"remove":   {"pool": pool, "item": ids[0]},
		"delete":   {"pool": pool},
		"fallback": {"pool": pool, "item": b64("evil")},
		"list":     {"pool": pool},
	} {
		out, code := q.poolCall(t, stranger, route, payload)
		if code != http.StatusNotFound || out["code"] != "ERR_POOL_NOT_FOUND" {
			t.Fatalf("stranger %s = %d %v", route, code, out)
		}
	}
	// Without a BRC-31 login the owner routes do not answer at all.
	for route, body := range map[string]string{"publish": `{"pool":"` + pool + `"}`, "delete": `{"pool":"` + pool + `"}`} {
		resp, err := http.Post(q.ts.URL+"/pools/"+route, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous /pools/%s = %d", route, resp.StatusCode)
		}
	}
	out, code := q.poolCall(t, owner, "list", map[string]any{"pool": pool})
	detail, _ := out["pool"].(map[string]any)
	if code != http.StatusOK || detail["items"] != float64(1) {
		t.Fatalf("the owner's pool after the attacks = %d %v", code, out)
	}
}

func TestPoolAnonymousClaimsLeaveEverySingleUseItemIntact(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	items := make([]string, 200)
	for i := range items {
		items[i] = fmt.Sprintf("single-%03d", i)
	}
	q.publish(t, owner, pool, items...)
	q.setFallback(t, owner, pool, "shared")

	var wg sync.WaitGroup
	work := make(chan struct{})
	var mu sync.Mutex
	bad := ""
	for w := 0; w < 20; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range work {
				a := claimRequest(q.ts.Client(), q.ts.URL, pool, "")
				got := ""
				if a.code == http.StatusOK && strings.Contains(string(a.body), b64("shared")) {
					got = "ok"
				}
				if got != "ok" {
					mu.Lock()
					bad = fmt.Sprintf("%d %s", a.code, a.body)
					mu.Unlock()
				}
			}
		}()
	}
	for i := 0; i < 1000; i++ {
		work <- struct{}{}
	}
	close(work)
	wg.Wait()
	if bad != "" {
		t.Fatalf("an anonymous claim did not get the fallback: %s", bad)
	}
	out, code := q.poolCall(t, owner, "list", map[string]any{"pool": pool})
	detail, _ := out["pool"].(map[string]any)
	if code != http.StatusOK || detail["items"] != float64(200) {
		t.Fatalf("pool after 1000 anonymous claims = %d %v", code, out)
	}
}

func TestPoolConcurrentCapabilityClaimsNeverRepeat(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	published := map[string]bool{}
	for batch := 0; batch < 4; batch++ {
		items := make([]string, 250)
		for i := range items {
			items[i] = fmt.Sprintf("item-%d-%03d", batch, i)
			published[items[i]] = true
		}
		q.publish(t, owner, pool, items...)
	}
	_, secret := q.create(t, owner, nil)

	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]int{}
	failures := []string{}
	work := make(chan struct{})
	for w := 0; w < 50; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range work {
				a := claimRequest(q.ts.Client(), q.ts.URL, pool, secret)
				mu.Lock()
				if a.code != http.StatusOK {
					failures = append(failures, fmt.Sprintf("%d %s", a.code, a.body))
				} else {
					got[string(a.body)]++
				}
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < 1000; i++ {
		work <- struct{}{}
	}
	close(work)
	wg.Wait()
	if len(failures) != 0 {
		t.Fatalf("%d claims failed, first: %s", len(failures), failures[0])
	}
	if len(got) != 1000 {
		t.Fatalf("1000 claims returned %d distinct items", len(got))
	}
	for body, n := range got {
		if n != 1 {
			t.Fatalf("a claim body was served %d times: %s", n, body)
		}
	}
	for item := range published {
		if got[`{"item":"`+b64(item)+`","status":"success"}`+"\n"] != 1 {
			t.Fatalf("item %q was not served exactly once", item)
		}
	}
}

func TestPoolExhaustedPoolReturnsTheFallback(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.publish(t, owner, pool, "only")
	_, secret := q.create(t, owner, nil)

	if got := claimedItem(t, q.claim(t, pool, secret)); got != "only" {
		t.Fatalf("first capability claim = %q", got)
	}
	if a := q.claim(t, pool, secret); a.code != http.StatusNotFound || string(a.body) != poolEmptyBody {
		t.Fatalf("exhausted pool without a fallback = %d %s", a.code, a.body)
	}
	if a := q.claim(t, pool, ""); a.code != http.StatusNotFound || string(a.body) != poolEmptyBody {
		t.Fatalf("anonymous claim without a fallback = %d %s", a.code, a.body)
	}
	q.setFallback(t, owner, pool, "reusable")
	for i := 0; i < 3; i++ {
		if got := claimedItem(t, q.claim(t, pool, secret)); got != "reusable" {
			t.Fatalf("exhausted claim %d = %q", i, got)
		}
		if got := claimedItem(t, q.claim(t, pool, "")); got != "reusable" {
			t.Fatalf("anonymous claim %d = %q", i, got)
		}
	}
}

func TestPoolInvalidCapabilityLooksLikeNoCapability(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, _, owner := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.publish(t, owner, pool, "single")
	q.setFallback(t, owner, pool, "shared")
	_, otherSecret := q.create(t, other, nil)
	revokedID, revokedSecret := q.create(t, owner, nil)
	if out, code := authPost(t, owner, q.ts.URL+"/queues/revoke", map[string]any{"id": revokedID}); code != http.StatusOK {
		t.Fatalf("revoke = %d %v", code, out)
	}

	reference := q.claim(t, pool, "")
	for name, secret := range map[string]string{
		"garbage": strings.Repeat("0", 64), "other owner's queue": otherSecret, "revoked": revokedSecret, "short": "x",
	} {
		a := q.claim(t, pool, secret)
		if a.code != reference.code || string(a.body) != string(reference.body) || !reflect.DeepEqual(a.header, reference.header) {
			t.Fatalf("%s: %d %q %v differ from no capability: %d %q %v", name, a.code, a.body, a.header, reference.code, reference.body, reference.header)
		}
	}
	// None of those took the single-use item.
	_, secret := q.create(t, owner, nil)
	if got := claimedItem(t, q.claim(t, pool, secret)); got != "single" {
		t.Fatalf("live capability claim = %q", got)
	}
}

func TestPoolRefusalIsByteIdentical(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, ownerHex, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.publish(t, owner, pool, "single")
	q.setFallback(t, owner, pool, "shared")
	suspendedPool := pool
	_, secret := q.create(t, owner, nil)

	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"owner":"`+ownerHex+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend owner = %d %s", a.code, a.body)
	}
	var reference *queueAnswer
	for name, c := range map[string][2]string{
		"suspended owner":      {suspendedPool, ""},
		"suspended with cap":   {suspendedPool, secret},
		"unknown":              {strings.Repeat("ab", capbox.IDBytes), ""},
		"malformed":            {"not-a-pool", ""},
		"uppercase":            {strings.ToUpper(pool), ""},
		"unknown with garbage": {strings.Repeat("cd", capbox.IDBytes), strings.Repeat("0", 64)},
	} {
		a := q.claim(t, c[0], c[1])
		if a.code != http.StatusNotFound || string(a.body) != poolRefusedBody {
			t.Fatalf("%s: %d %q", name, a.code, a.body)
		}
		if reference == nil {
			reference = &a
			continue
		}
		if !reflect.DeepEqual(a.header, reference.header) {
			t.Fatalf("%s: headers %v differ from %v", name, a.header, reference.header)
		}
	}
	// A suspended owner cannot publish or create a pool; resuming restores both.
	if out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64("x")}}); code != http.StatusForbidden || out["code"] != "ERR_OWNER_SUSPENDED" {
		t.Fatalf("publish while suspended = %d %v", code, out)
	}
	if out, code := q.poolCall(t, owner, "create", nil); code != http.StatusForbidden || out["code"] != "ERR_OWNER_SUSPENDED" {
		t.Fatalf("create while suspended = %d %v", code, out)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/resume", `{"owner":"`+ownerHex+`"}`); a.code != http.StatusOK {
		t.Fatalf("resume owner = %d %s", a.code, a.body)
	}
	if got := claimedItem(t, q.claim(t, pool, "")); got != "shared" {
		t.Fatalf("claim after resume = %q", got)
	}
}

func TestPoolQuotasAndLimitsOverHTTP(t *testing.T) {
	q := newPoolRig(t, capbox.Options{PoolsPerOwner: 2, PoolMaxItems: 2, PoolMaxItemBytes: 8, PoolClaimsPerIPPerMinute: 3})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.newPool(t, owner)
	if out, code := q.poolCall(t, owner, "create", nil); code != http.StatusTooManyRequests || out["code"] != "ERR_POOL_LIMIT" {
		t.Fatalf("third pool = %d %v", code, out)
	}
	if out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64("123456789")}}); code != http.StatusBadRequest || out["code"] != "ERR_INVALID_POOL_ITEM" {
		t.Fatalf("oversize item = %d %v", code, out)
	}
	q.publish(t, owner, pool, "a", "b")
	if out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64("c")}}); code != http.StatusTooManyRequests || out["code"] != "ERR_POOL_FULL" {
		t.Fatalf("overfull pool = %d %v", code, out)
	}
	q.setFallback(t, owner, pool, "shared")
	for i := 0; i < 3; i++ {
		if a := q.claim(t, pool, ""); a.code != http.StatusOK {
			t.Fatalf("claim %d = %d %s", i, a.code, a.body)
		}
	}
	a := q.claim(t, pool, "")
	a.codeIs(t, http.StatusTooManyRequests, "ERR_RATE_LIMITED")
	if a.header.Get("Retry-After") == "" {
		t.Fatalf("rate-limited claim has no Retry-After: %v", a.header)
	}
}

func TestPoolClaimAnswersTheCORSPreflight(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	req, err := http.NewRequest(http.MethodOptions, q.ts.URL+"/pool/"+strings.Repeat("ab", capbox.IDBytes)+"/claim", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", queueSecretHeader)
	resp, err := q.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	h := resp.Header
	if resp.StatusCode != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(h.Get("Access-Control-Allow-Methods"), "POST") ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), queueSecretHeader) {
		t.Fatalf("preflight = %d %v", resp.StatusCode, h)
	}
	a := q.claim(t, strings.Repeat("ab", capbox.IDBytes), "")
	if a.header.Get("Access-Control-Allow-Origin") != "*" || a.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("claim answer headers = %v", a.header)
	}
}

func TestPoolRoutesAreOffWithoutTheStore(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	q.srv.SetQueues(nil)
	a := q.claim(t, strings.Repeat("ab", capbox.IDBytes), "")
	a.codeIs(t, http.StatusNotFound, "ERR_QUEUES_DISABLED")
	_, _, owner := newKeyWallet(t)
	if out, code := q.poolCall(t, owner, "create", nil); code != http.StatusNotFound || out["code"] != "ERR_QUEUES_DISABLED" {
		t.Fatalf("pools/create with the store off = %d %v", code, out)
	}
}
