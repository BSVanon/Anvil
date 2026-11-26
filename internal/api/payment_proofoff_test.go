package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func decodeDirectOffer(t *testing.T, w *httptest.ResponseRecorder) directPaymentOffer {
	t.Helper()
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("got %d %s, want 402", w.Code, w.Body.String())
	}
	var offer directPaymentOffer
	if err := json.Unmarshal(w.Body.Bytes(), &offer); err != nil {
		t.Fatalf("decode payment offer: %v", err)
	}
	return offer
}

func TestProofOffSplitOffersDirectPaymentWithoutChallengeState(t *testing.T) {
	srv := testServer(t)
	node, app := testPayeeScript(t), appPayeeScript()
	seedEnvelopeAt(t, srv.envelopeStore, "split", `{"priced":true}`, time.Now().Unix(), &envelope.Monetization{
		Model: envelope.MonetizationSplit, PayeeLockingScriptHex: app, PriceSats: 50,
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: node,
		Resolver: NewTopicMonetizationResolver(srv.envelopeStore), AllowSplit: true,
	})
	w := serveGate(pg, http.MethodGet, "/data?topic=split", "", "")
	offer := decodeDirectOffer(t, w)
	if w.Header().Get("X402-Challenge") != "" {
		t.Fatal("response set X402-Challenge")
	}
	if offer.AmountSats != 150 || offer.PayeeLockingScriptHex != node || len(offer.Payees) != 2 {
		t.Fatalf("unexpected split offer: %+v", offer)
	}
	if !reflect.DeepEqual(offer.Accepts, []string{HeaderBSVPayment}) || offer.Code != codePaymentRequired {
		t.Fatalf("unexpected direct payment metadata: %+v", offer)
	}
}

func TestProofOffNodeOnlyWithoutBRC121OffersDirectPayment(t *testing.T) {
	payee := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee})
	w := serveGate(pg, http.MethodGet, "/status", "", "")
	offer := decodeDirectOffer(t, w)
	if offer.AmountSats != 100 || offer.PayeeLockingScriptHex != payee || len(offer.Payees) != 0 || offer.Code != codePaymentRequired {
		t.Fatalf("unexpected node offer: %+v", offer)
	}
	if w.Header().Get("X402-Challenge") != "" {
		t.Fatal("node-only offer advertised a challenge")
	}
}

func TestProofOffProofHeaderIsNeverVerified(t *testing.T) {
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t)})
	w := serveGate(pg, http.MethodGet, "/status", HeaderX402Proof, "not-base64")
	offer := decodeDirectOffer(t, w)
	if offer.Code != codeProofPaymentUnavailable || !strings.Contains(offer.Description, "proof payments aren't offered") {
		t.Fatalf("X402-Proof request did not get the unavailable offer: %+v", offer)
	}
}

func TestProofOffAcceptsSplitDirectPayment(t *testing.T) {
	srv := testServer(t)
	node, app := testPayeeScript(t), appPayeeScript()
	seedEnvelopeAt(t, srv.envelopeStore, "split-direct", `{"priced":true}`, time.Now().Unix(), &envelope.Monetization{
		Model: envelope.MonetizationSplit, PayeeLockingScriptHex: app, PriceSats: 50,
	})
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: node, ARCClient: arc,
		Resolver: NewTopicMonetizationResolver(srv.envelopeStore), AllowSplit: true,
	})
	if pg == nil {
		t.Fatal("gate was not built")
	}
	req := httptest.NewRequest(http.MethodGet, "/data?topic=split-direct", nil)
	req.Header.Set(HeaderBSVPayment, signedEFPaying(t, paidOut{node, 100}, paidOut{app, 50}))
	w := httptest.NewRecorder()
	served := false
	pg.Middleware(func(w http.ResponseWriter, r *http.Request) {
		served = true
		w.WriteHeader(http.StatusOK)
	})(w, req)
	if w.Code != http.StatusOK || !served {
		t.Fatalf("split direct payment was not accepted: %d %s", w.Code, w.Body.String())
	}
}

func TestProofOffKeepsChallengeFootprintCapBeforeOffer(t *testing.T) {
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t)})
	w := serveGate(pg, http.MethodGet, "/"+strings.Repeat("x", maxChallengeFootprint), "", "")
	if w.Code != http.StatusBadRequest || w.Header().Get("X402-Challenge") != "" {
		t.Fatalf("footprint cap did not precede the offer: %d %s", w.Code, w.Body.String())
	}
}

type unreadPaymentBody struct{ reads int }

func (b *unreadPaymentBody) Read([]byte) (int, error) {
	b.reads++
	return 0, http.ErrBodyReadAfterClose
}

func (b *unreadPaymentBody) Close() error { return nil }

func TestProofOffUnpaidRequestDoesNotReadBody(t *testing.T) {
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t)})
	body := &unreadPaymentBody{}
	req := httptest.NewRequest(http.MethodPost, "/broadcast", body)
	w := httptest.NewRecorder()
	pg.Middleware(func(http.ResponseWriter, *http.Request) { t.Fatal("unpaid request was served") })(w, req)
	if w.Code != http.StatusPaymentRequired || body.reads != 0 {
		t.Fatalf("unpaid request read its body: status=%d reads=%d", w.Code, body.reads)
	}
}
