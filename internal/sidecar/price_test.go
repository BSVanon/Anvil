package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Add and Set refuse every invalid pricing combination, and the message says
// why; pricing=sidecar requires auth=brc31, since its price is bound to a
// BRC-105 challenge that needs the caller's BRC-31 identity.
func TestPricingValidation(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		edit       func(*Entry)
	}{
		{"unknown pricing", "invalid sidecar pricing", func(e *Entry) { e.Pricing = "dynamic" }},
		{"empty pricing", "invalid sidecar pricing", func(e *Entry) { e.Pricing = "" }},
		{"fixed with a maximum", "max_price_sats is set only", func(e *Entry) { e.MaxPriceSats = 5 }},
		{"auth none, side-car priced", "requires auth=brc31", func(e *Entry) { e.Auth, e.Pricing, e.MaxPriceSats = "none", PricingSidecar, 5 }},
		{"side-car priced with a fixed price", "requires price_sats=0", func(e *Entry) { e.Pricing, e.MaxPriceSats, e.PriceSats = PricingSidecar, 5, 5 }},
		{"side-car priced without a maximum", "max_price_sats from 1", func(e *Entry) { e.Pricing = PricingSidecar }},
		{"side-car priced over the cap", "max_price_sats from 1", func(e *Entry) { e.Pricing, e.MaxPriceSats = PricingSidecar, 100000001 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			entry := DefaultEntry("x", exampleUpstream)
			tc.edit(&entry)
			if err := r.Add(entry); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Add = %v, want %q", err, tc.want)
			}
			if err := r.Add(DefaultEntry("x", exampleUpstream)); err != nil {
				t.Fatal(err)
			}
			if err := r.Set(entry); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Set = %v, want %q", err, tc.want)
			}
		})
	}
	for _, edit := range []func(*Entry){
		func(e *Entry) { e.Auth, e.PriceSats = "none", 7 },
		func(e *Entry) { e.Pricing, e.MaxPriceSats = PricingSidecar, 1 },
		func(e *Entry) { e.Pricing, e.MaxPriceSats = PricingSidecar, 100000000 },
	} {
		entry := DefaultEntry("x", exampleUpstream)
		edit(&entry)
		if err := New(t.TempDir(), nil).Add(entry); err != nil {
			t.Fatalf("valid entry %+v refused: %v", entry, err)
		}
	}
	var decoded Entry
	if err := json.Unmarshal([]byte(`{"name":"x","upstream":"`+exampleUpstream+`"}`), &decoded); err != nil ||
		decoded.Pricing != PricingFixed || decoded.MaxPriceSats != 0 {
		t.Fatalf("decoded defaults = %q %d, %v", decoded.Pricing, decoded.MaxPriceSats, err)
	}
}

func TestParsePrice(t *testing.T) {
	for value, want := range map[string]int64{"1": 1, "100": 100, "99": 99} {
		if got, ok := ParsePrice(value, 100); !ok || got != want {
			t.Errorf("ParsePrice(%q) = %d, %v", value, got, ok)
		}
	}
	for _, value := range []string{"", "0", "101", "01", "+1", "-1", "1.0", "1e2", " 1", "1 ", "0x10", "١", "99999999999"} {
		if got, ok := ParsePrice(value, 100); ok {
			t.Errorf("ParsePrice(%q) = %d, want refused", value, got)
		}
	}
}

// Quote returns a valid price from an unpaid forward's 402 and writes
// nothing; every other 402 on a pricing=sidecar entry is a 502 that writes
// nothing either. A fixed entry's 402 still passes through as before.
func TestQuoteAndForwardOnA402(t *testing.T) {
	price := "42"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(HeaderPrice, price)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, "side-car body")
	}))
	defer upstream.Close()
	r, fixed := healthyGeneration(t, upstream.URL)
	dynamic := fixed
	dynamic.Pricing, dynamic.MaxPriceSats, dynamic.PriceSats = PricingSidecar, 100, 0
	if err := r.Set(dynamic); err != nil {
		t.Fatal(err)
	}
	r.probe(t.Context(), r.services["x"])
	dynamic, _ = r.Get("x")
	call := func(paid bool) (int64, *Failure, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/svc/x/a", nil)
		if paid {
			failure := r.Forward(w, req, dynamic, Caller{IdentityKey: "k", SatoshisPaid: 42, Accepted: true, Txid: "t"})
			return 0, failure, w
		}
		got, failure := r.Quote(w, req, dynamic, Caller{IdentityKey: "k"})
		return got, failure, w
	}
	unwritten := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if len(w.Header()) != 0 || w.Body.Len() != 0 {
			t.Fatalf("wrote %v %q", w.Header(), w.Body)
		}
	}
	if got, failure, w := call(false); failure != nil || got != 42 {
		t.Fatalf("Quote = %d, %+v", got, failure)
	} else {
		unwritten(w)
	}
	for _, bad := range []string{"101", "0", "4 2"} {
		price = bad
		if got, failure, w := call(false); got != 0 || failure == nil || failure.Status != http.StatusBadGateway {
			t.Fatalf("Quote(%q) = %d, %+v", bad, got, failure)
		} else {
			unwritten(w)
		}
	}
	price = "42"
	if _, failure, w := call(true); failure == nil || failure.Status != http.StatusBadGateway {
		t.Fatalf("paid Forward on a 402 = %+v", failure)
	} else {
		unwritten(w)
	}
	if err := r.Set(fixed); err != nil {
		t.Fatal(err)
	}
	r.probe(t.Context(), r.services["x"])
	fixed, _ = r.Get("x")
	w := httptest.NewRecorder()
	if failure := r.Forward(w, httptest.NewRequest(http.MethodGet, "/svc/x/a", nil), fixed, Caller{IdentityKey: "unknown"}); failure == nil ||
		failure.Status != http.StatusBadGateway || w.Body.Len() != 0 || len(w.Header()) != 0 {
		t.Fatalf("fixed Forward = %+v %d %q %v", failure, w.Code, w.Body, w.Header())
	}
}
