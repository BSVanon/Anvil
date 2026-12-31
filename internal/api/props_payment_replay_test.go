package api

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func replayPropertyServer(t *testing.T) (*Server, *brc121Fix, map[string]string, string, string) {
	t.Helper()
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	payment, payee, extended := brc121PaymentParts(t, f, headers)
	f.pg.payeeScriptHex = payee
	srv := testServer(t)
	srv.paymentGate = f.pg
	rebuildRoutes(srv)
	return srv, f, headers, extended, payment.txid.String()
}

// replayPropertyPay pays path by kind. A third kind, "proof", predated the
// removed X402-Proof scheme and was dropped with it: a request carrying that
// header now gets a 402 direct-payment offer (ERR_PROOF_PAYMENT_UNAVAILABLE)
// like an unpaid request, never a successful payment, so there is nothing
// left to pay with under that name.
func replayPropertyPay(t *testing.T, srv *Server, kind, path, direct string, brc map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{}
	switch kind {
	case "direct":
		headers[HeaderBSVPayment] = direct
	case "brc121":
		headers = brc
	default:
		t.Fatalf("unknown payment kind %q", kind)
	}
	return getWithHeaders(srv, path, headers)
}

func TestPaymentReplayPropertyOneOutputServesOneHandlerRequest(t *testing.T) {
	usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	orders := [][]string{
		{"direct", "brc121", "direct"},
		{"brc121", "direct", "brc121"},
	}
	paths := []string{"/status", "/stats", "/data?topic=example:replay-x"}
	for _, order := range orders {
		t.Run(order[0]+" first", func(t *testing.T) {
			srv, _, brc, direct, txid := replayPropertyServer(t)
			for i, kind := range order {
				w := replayPropertyPay(t, srv, kind, paths[i], direct, brc)
				if i == 0 && w.Code != http.StatusOK {
					t.Fatalf("first %s use = %d: %s", kind, w.Code, w.Body.String())
				}
				if i > 0 {
					assertReplayPropertyRefusal(t, w, kind, txid, false)
				}
			}
		})
	}
}

func TestPaymentReplayPropertyDurableAndFailClosed(t *testing.T) {
	usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	t.Run("wallet record survives replay set restart", func(t *testing.T) {
		srv, f, brc, direct, txid := replayPropertyServer(t)
		if w := replayPropertyPay(t, srv, "brc121", "/status", direct, brc); w.Code != http.StatusOK {
			t.Fatalf("first payment = %d: %s", w.Code, w.Body.String())
		}
		f.pg.replays = newPaymentReplaySet(time.Hour, 16, time.Now)
		w := replayPropertyPay(t, srv, "brc121", "/stats", direct, brc)
		assertReplayPropertyRefusal(t, w, "brc121-wallet", txid, false)
	})

	for _, kind := range []string{"direct", "brc121"} {
		t.Run("full set "+kind, func(t *testing.T) {
			srv, f, brc, direct, txid := replayPropertyServer(t)
			f.pg.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
			other := replayTxID(1)
			if !f.pg.replays.begin(other) {
				t.Fatal("could not seed replay set")
			}
			f.pg.replays.end(other, true)
			w := replayPropertyPay(t, srv, kind, "/stats", direct, brc)
			assertReplayPropertyRefusal(t, w, kind, txid, true)
			if !noPaymentOffer(w) {
				t.Fatalf("full set %s advertised a payment: headers %v", kind, w.Header())
			}
		})
	}
}

func TestPaymentReplayPropertyDirectRecordSurvivesRestart(t *testing.T) {
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	dir := t.TempDir()
	newGate := func() *PaymentGate {
		return NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: dir,
		})
	}
	payment := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	txid := directReplayPropertyTxID(t, payment)
	runs := 0
	serve := func(pg *PaymentGate, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(HeaderBSVPayment, payment)
		w := httptest.NewRecorder()
		pg.Middleware(func(w http.ResponseWriter, _ *http.Request) {
			runs++
			w.WriteHeader(http.StatusNoContent)
		})(w, req)
		return w
	}
	first := newGate()
	if w := serve(first, "/status"); w.Code != http.StatusNoContent {
		t.Fatalf("first payment = %d: %s", w.Code, w.Body.String())
	}
	first.close()
	second := newGate()
	t.Cleanup(second.close)
	w := serve(second, "/stats")
	assertReplayPropertyRefusal(t, w, "direct", txid, false)
	if runs != 1 {
		t.Fatalf("protected handler ran %d times, want once", runs)
	}
}

func TestPaymentReplayPropertyCrossPathRefusalSurvivesReopen(t *testing.T) {
	usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	for _, firstKind := range []string{"brc121", "direct"} {
		t.Run(firstKind+" first", func(t *testing.T) {
			srv, f, brc, direct, txid := replayPropertyServer(t)
			if w := replayPropertyPay(t, srv, firstKind, "/status", direct, brc); w.Code != http.StatusOK {
				t.Fatalf("first %s payment = %d: %s", firstKind, w.Code, w.Body.String())
			}
			f.reopen(t)
			srv.paymentGate = f.pg
			rebuildRoutes(srv)
			secondKind := "brc121"
			wantKind := "brc121"
			if firstKind == "brc121" {
				secondKind = "direct"
				wantKind = "direct"
			}
			w := replayPropertyPay(t, srv, secondKind, "/stats", direct, brc)
			assertReplayPropertyRefusal(t, w, wantKind, txid, false)
		})
	}
}

func directReplayPropertyTxID(t *testing.T, payment string) string {
	t.Helper()
	raw, err := hex.DecodeString(payment)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tx.TxID().String()
}

func assertReplayPropertyRefusal(t *testing.T, w *httptest.ResponseRecorder, kind, txid string, full bool) {
	t.Helper()
	status, code, retry := http.StatusPaymentRequired, codePaymentReplayed, ""
	// GR3 keeps the replay response fixed and omits the payment txid.
	message := "direct payment rejected: payment transaction was already used: one transaction pays for one request"
	if kind == "brc121" {
		code = codeBRC121Replayed
		message = "BRC-121 payment refused: payment was already used: one transaction pays for one request"
	}
	if kind == "brc121-wallet" {
		code = codeBRC121Replayed
		message = "BRC-121 payment refused: payment was already used: one transaction pays for one request"
	}
	if full {
		status, retry = http.StatusServiceUnavailable, "60"
		code = codePaymentReplayFull
		message = "direct payment rejected: " + errPaymentReplayFull.msg
		if kind == "brc121" {
			code = codeBRC121Busy
			message = "BRC-121 payment refused: the node cannot process the payment now; retry the same payment shortly"
		}
	}
	want := codedError{Status: "error", Code: code, Description: message, Error: message}
	var got codedError
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s refusal: %v: %s", kind, err, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &shape); err != nil || len(shape) != 4 {
		t.Fatalf("%s refusal JSON shape=%v err=%v", kind, shape, err)
	}
	if w.Code != status || got != want || w.Header().Get("Retry-After") != retry {
		t.Fatalf("%s refusal = status %d retry %q body %+v, want %d %q %+v", kind, w.Code, w.Header().Get("Retry-After"), got, status, retry, want)
	}
}
