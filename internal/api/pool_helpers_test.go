package api

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func init() {
	// The claim pools service is on and off with the capability box store.
	serviceToggles["claim_pools"] = func(t *testing.T, s *Server, on bool) { serviceToggles["queues"](t, s, on) }
}

// poolRig is a queue rig whose limits never bite, unless the test sets them.
func newPoolRig(t *testing.T, opts capbox.Options) *queueRig {
	t.Helper()
	if opts.PoolClaimsPerMinute == 0 {
		opts.PoolClaimsPerMinute = 1_000_000
	}
	if opts.PoolClaimsPerIPPerMinute == 0 {
		opts.PoolClaimsPerIPPerMinute = 1_000_000
	}
	if opts.PoolMaxItems == 0 {
		opts.PoolMaxItems = 5000
	}
	return newQueueRig(t, opts, func(s *Server) {
		// Raise the shared address limiter in place, before any request.
		s.messageboxLimiter.rate, s.messageboxLimiter.burst = 1_000_000, 1_000_000
	})
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func (q *queueRig) poolCall(t *testing.T, owner sdkwallet.Interface, route string, payload map[string]any) (map[string]any, int) {
	t.Helper()
	if payload == nil {
		payload = map[string]any{}
	}
	return authPost(t, owner, q.ts.URL+"/pools/"+route, payload)
}

func (q *queueRig) newPool(t *testing.T, owner sdkwallet.Interface) string {
	t.Helper()
	out, code := q.poolCall(t, owner, "create", nil)
	pool, _ := out["pool"].(map[string]any)
	id, _ := pool["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("pools/create = %d %v", code, out)
	}
	return id
}

func (q *queueRig) publish(t *testing.T, owner sdkwallet.Interface, pool string, items ...string) []string {
	t.Helper()
	encoded := make([]string, len(items))
	for i, item := range items {
		encoded[i] = b64(item)
	}
	out, code := q.poolCall(t, owner, "publish", map[string]any{"pool": pool, "items": encoded})
	raw, _ := out["item_ids"].([]any)
	if code != http.StatusOK || len(raw) != len(items) {
		t.Fatalf("pools/publish = %d %v", code, out)
	}
	ids := make([]string, len(raw))
	for i, v := range raw {
		ids[i], _ = v.(string)
	}
	return ids
}

func (q *queueRig) setFallback(t *testing.T, owner sdkwallet.Interface, pool, item string) {
	t.Helper()
	if out, code := q.poolCall(t, owner, "fallback", map[string]any{"pool": pool, "item": b64(item)}); code != http.StatusOK {
		t.Fatalf("pools/fallback = %d %v", code, out)
	}
}

// claim POSTs a claim as an anonymous client, with the capability when set.
func (q *queueRig) claim(t *testing.T, pool, capability string) queueAnswer {
	t.Helper()
	return claimRequest(q.ts.Client(), q.ts.URL, pool, capability)
}

func claimRequest(client *http.Client, base, pool, capability string) queueAnswer {
	req, err := http.NewRequest(http.MethodPost, base+"/pool/"+pool+"/claim", strings.NewReader(""))
	if err != nil {
		panic(err)
	}
	if capability != "" {
		req.Header.Set(queueSecretHeader, capability)
	}
	resp, err := client.Do(req)
	if err != nil {
		return queueAnswer{code: -1, body: []byte(err.Error())}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return queueAnswer{code: resp.StatusCode, body: raw, header: resp.Header}
}

// claimed returns the base64-decoded item of a successful claim.
func claimedItem(t *testing.T, a queueAnswer) string {
	t.Helper()
	if a.code != http.StatusOK {
		t.Fatalf("claim = %d %s", a.code, a.body)
	}
	body := string(a.body)
	const marker = `"item":"`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("claim body = %s", body)
	}
	rest := body[i+len(marker):]
	raw, err := base64.StdEncoding.DecodeString(rest[:strings.Index(rest, `"`)])
	if err != nil {
		t.Fatalf("claim item: %v", err)
	}
	return string(raw)
}
