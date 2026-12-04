package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBRC105PaymentDetectionKeepsRawEFUnchanged(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{`{"derivationPrefix":"p"}`, true},
		{` { "transaction": "AA==" } `, true},
		{`null`, false},
		{`[]`, false},
		{`"abcd"`, false},
		{`01000000`, false},
		{`{broken`, false},
		{`{} trailing`, false},
	} {
		if got := isBRC105Payment(tc.value); got != tc.want {
			t.Errorf("isBRC105Payment(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

func FuzzBRC105PaymentDetection(f *testing.F) {
	for _, seed := range []string{"", "00", "{}", "[]", "null", `{"transaction":"AA=="}`, "{", "{} trailing"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		got := isBRC105Payment(value)
		var object map[string]json.RawMessage
		want := json.Unmarshal([]byte(value), &object) == nil && object != nil
		if got != want {
			t.Fatalf("classification = %v, want %v for %q", got, want, value)
		}
	})
}

func TestBRC105OversizedJSONObjectNeverFallsThroughToEF(t *testing.T) {
	value := `{"padding":"` + strings.Repeat("x", maxPaymentHeaderBytes) + `"}`
	if !isBRC105Payment(value) {
		t.Fatal("oversized JSON object was not classified as BRC-105")
	}
	if _, err := parseBRC105Payment(value); !errors.Is(err, errPaymentHeaderTooLarge) {
		t.Fatalf("oversized BRC-105 parse error = %v", err)
	}
}

func TestBRC105OnlyOffersSingleNodePayee(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir()})
	t.Cleanup(pg.close)
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	node := *pg.nodePayee(req.URL.Path)
	if !pg.offersBRC105(req, []Payee{node}, false, false) {
		t.Fatal("single node payee was not eligible")
	}
	multi := []Payee{node, {Role: "content", LockingScriptHex: appPayeeScript(), AmountSats: 1}}
	if pg.offersBRC105(req, multi, false, false) {
		t.Fatal("multi-payee request offered BRC-105")
	}
}
