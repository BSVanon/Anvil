package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func TestPoolByteCapsAnswerWithTheirOwnCodes(t *testing.T) {
	q := newPoolRig(t, capbox.Options{PoolOwnerMaxBytes: 50, PoolMaxStoreBytes: 80})
	_, _, owner := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	pool := q.newPool(t, owner)
	otherPool := q.newPool(t, other)
	q.publish(t, owner, pool, strings.Repeat("a", 40))
	out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64(strings.Repeat("b", 20))}})
	if code != http.StatusTooManyRequests || out["code"] != "ERR_POOL_FULL" {
		t.Fatalf("owner cap = %d %v", code, out)
	}
	// The node cap: another identity is under its own cap but not the node's.
	q.publish(t, other, otherPool, strings.Repeat("c", 30))
	out, code = q.poolCall(t, other, "publish", map[string]any{"pool": otherPool, "items": []string{b64(strings.Repeat("d", 15))}})
	if code != http.StatusTooManyRequests || out["code"] != "ERR_POOL_STORE_FULL" ||
		out["status"] != "error" || out["description"] != "Node pool store is full." || out["error"] != out["description"] {
		t.Fatalf("node cap = %d %v", code, out)
	}
	out, code = q.poolCall(t, other, "fallback", map[string]any{"pool": otherPool, "item": b64(strings.Repeat("e", 15))})
	if code != http.StatusTooManyRequests || out["code"] != "ERR_POOL_STORE_FULL" {
		t.Fatalf("node cap on a fallback = %d %v", code, out)
	}
}

func TestPoolOperatorInfoAndSuspendByPoolID(t *testing.T) {
	q := newPoolRig(t, capbox.Options{})
	_, ownerHex, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.publish(t, owner, pool, "one", "two")
	q.setFallback(t, owner, pool, "shared")

	info := q.admin(t, http.MethodGet, "/admin/boxes?pool="+pool, "")
	var view struct {
		Pool capbox.AdminPool `json:"pool"`
	}
	if info.code != http.StatusOK || json.Unmarshal(info.body, &view) != nil ||
		view.Pool.Owner != ownerHex || view.Pool.Items != 2 || view.Pool.Bytes != int64(len("one")+len("two")+len("shared")) {
		t.Fatalf("pool info = %d %s", info.code, info.body)
	}
	for _, leak := range []string{"one", "two", "shared", b64("one")} {
		if strings.Contains(string(info.body), `"`+leak+`"`) {
			t.Fatalf("pool info carries an item: %s", info.body)
		}
	}
	if a := q.admin(t, http.MethodGet, "/admin/boxes?pool="+strings.Repeat("ab", capbox.IDBytes), ""); a.code != http.StatusNotFound {
		t.Fatalf("info on an unknown pool = %d %s", a.code, a.body)
	}

	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"pool":"`+pool+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend pool = %d %s", a.code, a.body)
	}
	got := q.claim(t, pool, "")
	unknown := q.claim(t, strings.Repeat("ab", capbox.IDBytes), "")
	if got.code != http.StatusNotFound || string(got.body) != string(unknown.body) || got.code != unknown.code {
		t.Fatalf("suspended pool = %d %s, unknown pool = %d %s", got.code, got.body, unknown.code, unknown.body)
	}
	for k := range unknown.header {
		if got.header.Get(k) != unknown.header.Get(k) {
			t.Fatalf("header %s differs: %q vs %q", k, got.header.Get(k), unknown.header.Get(k))
		}
	}
	if out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": []string{b64("x")}}); code != http.StatusNotFound || out["code"] != "ERR_POOL_NOT_FOUND" {
		t.Fatalf("publish to a suspended pool = %d %v", code, out)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"pool":"`+pool+`","owner":"`+ownerHex+`"}`); a.code != http.StatusBadRequest {
		t.Fatalf("two targets = %d", a.code)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"pool":"`+strings.Repeat("cd", capbox.IDBytes)+`"}`); a.code != http.StatusNotFound {
		t.Fatalf("suspend unknown pool = %d %s", a.code, a.body)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/resume", `{"pool":"`+pool+`"}`); a.code != http.StatusOK {
		t.Fatalf("resume pool = %d %s", a.code, a.body)
	}
	if item := claimedItem(t, q.claim(t, pool, "")); item != "shared" {
		t.Fatalf("claim after resume = %q", item)
	}

	// Operator only: no token, and an identity that is not an operator.
	resp, err := http.Get(q.ts.URL + "/admin/boxes?pool=" + pool)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous pool info = %d", resp.StatusCode)
	}
	if _, code := authPost(t, owner, q.ts.URL+"/admin/boxes/suspend", map[string]string{"pool": pool}); code != http.StatusForbidden {
		t.Fatalf("non-operator pool suspend = %d", code)
	}
}

func TestPoolSmallOwnerRoutesHaveASmallBodyBound(t *testing.T) {
	for _, route := range []string{"create", "list", "remove", "delete"} {
		if got := brc31BodyRoutes["POST /pools/"+route].route.MaxBody; got != int64(maxPoolSmallBody) {
			t.Errorf("/pools/%s body bound = %d, want %d", route, got, maxPoolSmallBody)
		}
	}
	for _, route := range []string{"publish", "fallback"} {
		if got := brc31BodyRoutes["POST /pools/"+route].route.MaxBody; got != int64(maxPoolOwnerBody) {
			t.Errorf("/pools/%s body bound = %d, want %d", route, got, maxPoolOwnerBody)
		}
	}
}

func TestPoolRetryAfterIsTheSecondsUntilTheNextToken(t *testing.T) {
	q := newPoolRig(t, capbox.Options{PoolClaimsPerMinute: 2})
	_, _, owner := newKeyWallet(t)
	pool := q.newPool(t, owner)
	q.setFallback(t, owner, pool, "shared")
	for i := 0; i < 2; i++ {
		if a := q.claim(t, pool, ""); a.code != http.StatusOK {
			t.Fatalf("claim %d = %d", i, a.code)
		}
	}
	a := q.claim(t, pool, "")
	a.codeIs(t, http.StatusTooManyRequests, "ERR_RATE_LIMITED")
	secs, err := strconv.Atoi(a.header.Get("Retry-After"))
	if err != nil || secs < 25 || secs > 30 {
		t.Fatalf("Retry-After = %q, want about 30 at 2 claims a minute", a.header.Get("Retry-After"))
	}
}
