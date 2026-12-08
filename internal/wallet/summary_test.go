package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// countingSummarySource is a summaryStore that counts its calls.
type countingSummarySource struct {
	balances map[string]uint64
	txs      map[wdk.TxStatus]int64
	fail     error
	calls    atomic.Int32
}

func (c *countingSummarySource) Balance(_ context.Context, basket string) (uint64, bool, error) {
	c.calls.Add(1)
	return c.balances[basket], false, c.fail
}

func (c *countingSummarySource) TxCount(_ context.Context, status wdk.TxStatus) (int64, error) {
	c.calls.Add(1)
	return c.txs[status], c.fail
}

func summaryMux(nw *NodeWallet, allow func(*http.Request) bool) *http.ServeMux {
	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !allow(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	})
	return mux
}

func getSummary(t *testing.T, mux *http.ServeMux) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/wallet/summary", nil))
	return rec
}

// T-3.1: a balance above 2^32 sats is exact through the route.
func TestSummaryBalanceAboveFourBillionIsExact(t *testing.T) {
	nw := &NodeWallet{summarySource: &countingSummarySource{
		balances: map[string]uint64{"default": 6_000_000_000, "earnings": 4_294_967_296},
	}}
	rec := getSummary(t, summaryMux(nw, func(*http.Request) bool { return true }))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got WalletSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Balances["default"] != 6_000_000_000 || got.Balances["earnings"] != 4_294_967_296 {
		t.Fatalf("balances %v", got.Balances)
	}
}

// The summary makes a fixed number of storage calls, whatever the wallet holds.
func TestSummaryCallCountIsFixed(t *testing.T) {
	want := int32(len(summaryBaskets) + len(summaryStatuses))
	for _, size := range []int64{0, 1, 250_000} {
		src := &countingSummarySource{
			balances: map[string]uint64{"default": uint64(size)},
			txs:      map[wdk.TxStatus]int64{wdk.TxStatusSending: size, wdk.TxStatusFailed: size},
		}
		nw := &NodeWallet{summarySource: src}
		if _, err := nw.Summary(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := src.calls.Load(); got != want {
			t.Fatalf("size %d: %d storage calls, want %d", size, got, want)
		}
	}
}

func TestSummaryRefusesWithoutOperatorAuth(t *testing.T) {
	src := &countingSummarySource{}
	nw := &NodeWallet{summarySource: src}
	mux := summaryMux(nw, func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer operator" })
	if rec := getSummary(t, mux); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: status %d", rec.Code)
	}
	if src.calls.Load() != 0 {
		t.Fatal("the summary read storage for an unauthenticated request")
	}
	req := httptest.NewRequest("GET", "/wallet/summary", nil)
	req.Header.Set("Authorization", "Bearer operator")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("operator: status %d", rec.Code)
	}
}

func TestSummaryStorageFaultIsABareError(t *testing.T) {
	nw := &NodeWallet{summarySource: &countingSummarySource{fail: errors.New("SECRET-PATH /var/lib/anvil/wallet.db broke")}}
	rec := getSummary(t, summaryMux(nw, func(*http.Request) bool { return true }))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SECRET") || strings.Contains(rec.Body.String(), "/var/") {
		t.Fatalf("the raw error reached the client: %s", rec.Body.String())
	}
}

var summaryHex64 = regexp.MustCompile(`[0-9a-fA-F]{64}`)

// T-3.3: a real wallet that holds transactions and outputs answers with
// counts only: every key and string in the answer is a basket or a status
// name, or a reconciler field; none is a txid, outpoint, address or script.
func TestSummaryOfARealWalletIsCountOnly(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	txid := fundStorageWallet(t, nw)
	rec := getSummary(t, summaryMux(nw, func(*http.Request) bool { return true }))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, txid) || summaryHex64.MatchString(body) {
		t.Fatalf("the summary names a transaction: %s", body)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, b := range summaryBaskets {
		allowed[b] = true
	}
	for _, s := range summaryStatuses {
		allowed[string(s)] = true
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if path == "balances" || path == "transactions" {
					if !allowed[k] {
						t.Fatalf("unexpected key %q under %s", k, path)
					}
				}
				walk(k, child)
			}
		case string:
			if path != "last_cycle_at" { // a timestamp
				t.Fatalf("unexpected string %q at %s", x, path)
			}
		}
	}
	walk("", raw)
	var got WalletSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Balances["default"] == 0 {
		t.Fatalf("a funded wallet shows no default balance: %v", got.Balances)
	}
	total := int64(0)
	for _, n := range got.Transactions {
		total += n
	}
	if total == 0 {
		t.Fatalf("a funded wallet shows no transaction: %v", got.Transactions)
	}
	if _, ok := raw["repair_active"]; !ok {
		t.Fatal("no repair_active in the summary")
	}
}

// A wallet that has not been used yet has no user row: it holds nothing and
// still answers.
func TestSummaryOfAFreshWalletIsZero(t *testing.T) {
	mux, _ := testMux(t)
	rec := getSummary(t, mux)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got WalletSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Balances) != len(summaryBaskets) || got.Balances["default"] != 0 || len(got.Transactions) != len(summaryStatuses) {
		t.Fatalf("summary %+v", got)
	}
}
