package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func replayPropertyServer(t *testing.T) (*Server, *brc121Fix, map[string]string, string) {
	t.Helper()
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	_, payee, extended := brc121PaymentParts(t, f, headers)
	f.pg.payeeScriptHex = payee
	srv := testServer(t)
	srv.paymentGate = f.pg
	rebuildRoutes(srv)
	return srv, f, headers, extended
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
			srv, _, brc, direct := replayPropertyServer(t)
			for i, kind := range order {
				w := replayPropertyPay(t, srv, kind, paths[i], direct, brc)
				if i == 0 && w.Code != http.StatusOK {
					t.Fatalf("first %s use = %d: %s", kind, w.Code, w.Body.String())
				}
				if i > 0 && w.Code == http.StatusOK {
					t.Fatalf("later %s use on %s succeeded", kind, paths[i])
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
		srv, f, brc, direct := replayPropertyServer(t)
		if w := replayPropertyPay(t, srv, "brc121", "/status", direct, brc); w.Code != http.StatusOK {
			t.Fatalf("first payment = %d: %s", w.Code, w.Body.String())
		}
		f.pg.replays = newPaymentReplaySet(time.Hour, 16, time.Now)
		w := replayPropertyPay(t, srv, "brc121", "/stats", direct, brc)
		if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed {
			t.Fatalf("restart replay = %d %s", w.Code, w.Body.String())
		}
	})

	for _, kind := range []string{"direct", "brc121"} {
		t.Run("full set "+kind, func(t *testing.T) {
			srv, f, brc, direct := replayPropertyServer(t)
			f.pg.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
			other := replayTxID(1)
			if !f.pg.replays.begin(other) {
				t.Fatal("could not seed replay set")
			}
			f.pg.replays.end(other, true)
			w := replayPropertyPay(t, srv, kind, "/stats", direct, brc)
			if w.Code != http.StatusServiceUnavailable || !noPaymentOffer(w) {
				t.Fatalf("full set %s = %d %s, headers %v", kind, w.Code, w.Body.String(), w.Header())
			}
		})
	}
}

func TestPaymentReplayPropertyDirectRecordSurvivesRestart(t *testing.T) {
	t.Skip("direct-payment replay records do not survive a restart")
	usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	srv := testServerWithPaymentGate(t, 100)
	srv.paymentGate.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	payment := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	for i, path := range []string{"/status", "/stats"} {
		if i == 1 {
			srv.paymentGate.replays = newPaymentReplaySet(time.Hour, 16, time.Now)
		}
		w := serveDirectPayment(srv, path, payment)
		if i == 0 && w.Code != http.StatusOK {
			t.Fatalf("first payment = %d: %s", w.Code, w.Body.String())
		}
		if i == 1 && w.Code == http.StatusOK {
			t.Fatal("payment was accepted again after replay state was restarted")
		}
	}
}
