package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

// This file pins the 402 response for every payment path that survives the
// removal of the deprecated X402-Proof scheme: the unpaid offer, a valid
// X-Bsv-Payment, a BRC-121 offer, and — critically — the handling of a
// request that still sends an X402-Proof header. Before the scheme's
// removal, these tests built this same configuration explicitly with
// NewPaymentGate's NoProofScheme: true (production already ran with
// x402_proof_scheme=false, the default); now that the scheme and that field
// are gone, goldenGate's construction below is the only configuration there
// is. The assertions are unchanged from before removal — this file is the
// proof that they still hold.

// goldenGate builds a PaymentGate the way a production node builds one: no
// challenge issuance, every payment either X-Bsv-Payment or none.
func goldenGate(t *testing.T, priceSats int) *PaymentGate {
	t.Helper()
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats:      priceSats,
		PayeeScriptHex: testPayeeScript(t),
	})
	if pg == nil {
		t.Fatal("goldenGate: NewPaymentGate returned nil")
	}
	return pg
}

// goldenRequest runs method/target through pg's middleware with one optional
// header set, in front of a 200 handler.
func goldenRequest(pg *PaymentGate, method, target, header, value string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "localhost"
	if header != "" {
		req.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	pg.Middleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })(w, req)
	return w
}

// TestGoldenUnpaidRequestGetsDirectPaymentOffer pins the 402 an unpaid
// request gets: a JSON body naming the price and payee script,
// ERR_PAYMENT_REQUIRED, X-Bsv-Payment the only accepted method, and no
// X402-Challenge header — no challenge coin minted.
func TestGoldenUnpaidRequestGetsDirectPaymentOffer(t *testing.T) {
	pg := goldenGate(t, 100)
	w := goldenRequest(pg, http.MethodGet, "/status", "", "")
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("unpaid request: got %d %s, want 402", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("unpaid request: Content-Type %q, want application/json", ct)
	}
	if w.Header().Get("X402-Challenge") != "" {
		t.Fatal("unpaid request minted a challenge coin; want none")
	}
	var offer directPaymentOffer
	if err := json.Unmarshal(w.Body.Bytes(), &offer); err != nil {
		t.Fatalf("decode offer: %v", err)
	}
	payee := testPayeeScript(t)
	if offer.AmountSats != 100 || offer.PayeeLockingScriptHex != payee ||
		len(offer.Accepts) != 1 || offer.Accepts[0] != HeaderBSVPayment ||
		offer.Code != codePaymentRequired || offer.Description != "" {
		t.Fatalf("unpaid offer = %+v, want amount 100, payee %s, accepts [%s], code %s, no description",
			offer, payee, HeaderBSVPayment, codePaymentRequired)
	}
}

// TestGoldenXBsvPaymentSucceeds pins that a valid X-Bsv-Payment still pays:
// 200, a non-empty X402-Receipt, and the wrapped handler runs.
func TestGoldenXBsvPaymentSucceeds(t *testing.T) {
	pg := goldenGate(t, 100)
	pg.arcClient = mockARCServer(t)
	ef, err := buildSignedDirectPaymentTx(t, testPayeeScript(t), 100).EFHex()
	if err != nil {
		t.Fatalf("serialize extended format: %v", err)
	}
	w := goldenRequest(pg, http.MethodGet, "/status", HeaderBSVPayment, ef)
	if w.Code != http.StatusOK {
		t.Fatalf("valid X-Bsv-Payment: got %d %s, want 200", w.Code, w.Body.String())
	}
	if w.Header().Get(HeaderX402Receipt) == "" {
		t.Fatal("valid X-Bsv-Payment: no X402-Receipt header")
	}
}

// TestGoldenX402ProofHeaderIsTreatedAsNoPayment pins the two shapes a
// request carrying a non-empty X402-Proof can arrive in — alone, and
// alongside a valid X-Bsv-Payment — and confirms both get exactly the same
// answer: 402, ERR_PROOF_PAYMENT_UNAVAILABLE, the fixed description, an
// Accepts naming only X-Bsv-Payment, no X402-Receipt, no X402-Challenge, the
// wrapped handler never runs, and — the case that matters most for the
// second shape, since it is the one with a payment attached — ARC is never
// called. (An X402-Proof header set to the empty string is indistinguishable, at
// r.Header.Get, from the header being absent, so it takes the ordinary
// unpaid-offer path covered by TestGoldenUnpaidRequestGetsDirectPaymentOffer
// — not this one.) This is the one branch that must be identical before and
// after the scheme's removal: today it is reached because NoProofScheme is
// true; after removal it is the only way a non-empty X402-Proof header is
// ever answered.
func TestGoldenX402ProofHeaderIsTreatedAsNoPayment(t *testing.T) {
	validPayment, err := buildSignedDirectPaymentTx(t, testPayeeScript(t), 100).EFHex()
	if err != nil {
		t.Fatalf("serialize extended format: %v", err)
	}
	for _, tc := range []struct {
		name        string
		proof       string
		alsoPayment string
	}{
		{name: "garbage proof alone", proof: "not-a-real-proof"},
		{name: "proof alongside a valid X-Bsv-Payment", proof: "not-a-real-proof", alsoPayment: validPayment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg := goldenGate(t, 100)
			// A real, working ARC client, counting calls — not
			// mockARCServer's, so "ARC never called" below is a check that
			// could actually fail, not one that passes vacuously because
			// nothing was wired to receive a call.
			var arcCalls int
			arcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				arcCalls++
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: submittedTxID(t, r), Status: "SEEN_ON_NETWORK"})
			}))
			t.Cleanup(arcSrv.Close)
			pg.arcClient = txrelay.NewARCClient(arcSrv.URL, "")

			req := httptest.NewRequest(http.MethodGet, "/status", nil)
			req.Host = "localhost"
			req.Header.Set(HeaderX402Proof, tc.proof)
			if tc.alsoPayment != "" {
				req.Header.Set(HeaderBSVPayment, tc.alsoPayment)
			}
			ran := false
			w := httptest.NewRecorder()
			pg.Middleware(func(http.ResponseWriter, *http.Request) { ran = true })(w, req)
			if ran {
				t.Fatal("the wrapped handler ran for a request carrying X402-Proof")
			}
			if w.Code != http.StatusPaymentRequired {
				t.Fatalf("got %d %s, want 402", w.Code, w.Body.String())
			}
			if w.Header().Get(HeaderX402Receipt) != "" || w.Header().Get("X402-Challenge") != "" {
				t.Fatal("got a receipt or challenge header for a request carrying X402-Proof")
			}
			if arcCalls != 0 {
				t.Fatalf("ARC was called %d times for a request carrying X402-Proof", arcCalls)
			}
			var offer directPaymentOffer
			if err := json.Unmarshal(w.Body.Bytes(), &offer); err != nil {
				t.Fatalf("decode offer: %v", err)
			}
			if offer.Code != codeProofPaymentUnavailable || offer.Description != "proof payments aren't offered by this node" {
				t.Fatalf("offer = %+v, want code %s and the fixed description", offer, codeProofPaymentUnavailable)
			}
			if len(offer.Accepts) != 1 || offer.Accepts[0] != HeaderBSVPayment {
				t.Fatalf("offer.Accepts = %v, want [%s]", offer.Accepts, HeaderBSVPayment)
			}
		})
	}
}

// TestGoldenBRC121OfferUnaffected pins that a BRC-121 offer is still what an
// unpaid request gets when the node advertises BRC-121 (brc121.go), and that
// it never carries X402-Challenge either.
func TestGoldenBRC121OfferUnaffected(t *testing.T) {
	pg := goldenGate(t, 100)
	pg.brc121 = &brc121Gate{server: "server"}
	w := goldenRequest(pg, http.MethodGet, "/status", "", "")
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("got %d %s, want 402", w.Code, w.Body.String())
	}
	if w.Header().Get(headerBRC121Sats) != "100" {
		t.Fatalf("want a BRC-121 offer of 100 sats, got headers %v", w.Header())
	}
	if w.Header().Get("X402-Challenge") != "" {
		t.Fatal("a BRC-121 offer also minted a challenge")
	}
}
