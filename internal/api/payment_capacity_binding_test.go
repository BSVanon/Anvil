package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestBRC121FullReplaySetKeepsBindingRefusal(t *testing.T) {
	f := newBRC121Fix(t, 100)
	f.pg.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
	f.arc.answer("STORED", 0)
	headers := f.payment(t, 100, brc121Pay{})
	const addr = "192.0.2.1:1"
	if w := f.serve(brc121Path, addr, headers); w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept {
		t.Fatalf("pending payment = %d %s", w.Code, w.Body.String())
	}
	f.arc.answer("SEEN_ON_NETWORK", 0)
	if w := f.serve(brc121Path, addr, f.payment(t, 100, brc121Pay{})); w.Code != http.StatusOK {
		t.Fatalf("filling payment = %d %s", w.Code, w.Body.String())
	}
	assertCapacityResponse(t, f.serve("/stats", addr, headers), 402, "ERR_BRC121_REPLAYED",
		"BRC-121 payment refused: payment was already used: one transaction pays for one request",
		http.Header{
			"Content-Type": {"application/json"}, http.CanonicalHeaderKey(headerBRC121Sats): {"100"},
			http.CanonicalHeaderKey(headerBRC121Server): {f.pg.brc121.server},
			"Access-Control-Expose-Headers":             {headerBRC121Sats + ", " + headerBRC121Server},
		})
}

func TestDirectFullReplaySetKeepsBindingRefusal(t *testing.T) {
	payee, ef, _ := directK3Payment(t)
	var submits, services atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	t.Cleanup(pg.close)
	pg.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
	occupied := chainhash.DoubleHashH([]byte("accepted payment"))
	if !pg.replays.begin(occupied) {
		t.Fatal("could not fill replay set")
	}
	pg.replays.end(occupied, true)
	assertCapacityResponse(t, serveDirectRecovery(pg, "/stats", ef, &services), 503, "ERR_PAYMENT_REPLAY_FULL",
		"direct payment rejected: payment replay protection is full; retry the same transaction after capacity expires",
		http.Header{"Content-Type": {"application/json"}, "Retry-After": {"60"}})
	assertCapacityResponse(t, serveDirectRecovery(pg, "/status", ef, &services), 402, "ERR_PAYMENT_REPLAYED",
		// GR3 keeps the replay response fixed and omits the payment txid.
		"direct payment rejected: payment transaction was already used: one transaction pays for one request",
		http.Header{"Content-Type": {"application/json"}})
	if submits.Load() != 0 || services.Load() != 0 {
		t.Fatal("capacity or replay refusal submitted a payment or ran service")
	}
}

func assertCapacityResponse(t *testing.T, got *httptest.ResponseRecorder, status int, code, message string, headers http.Header) {
	t.Helper()
	body := fmt.Sprintf("{\"status\":\"error\",\"code\":%q,\"description\":%q,\"error\":%q}\n", code, message, message)
	if got.Code != status || got.Body.String() != body || !reflect.DeepEqual(got.Result().Header, headers) {
		t.Fatalf("response differs from base: got %d %q %v; want %d %q %v",
			got.Code, got.Body.String(), got.Result().Header, status, body, headers)
	}
}
