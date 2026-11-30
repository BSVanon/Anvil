package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func recoveryHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: make(http.Header),
		Body: io.NopCloser(bytes.NewBufferString(body)),
	}
}

func serveDirectRecovery(pg *PaymentGate, target, payment string, runs *atomic.Int32) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Host = "localhost"
	req.Header.Set(HeaderBSVPayment, payment)
	w := httptest.NewRecorder()
	pg.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		runs.Add(1)
		w.WriteHeader(http.StatusOK)
	})(w, req)
	return w
}

func TestDirectUncertainDuplicateRecoveryIsBoundAndSingleUse(t *testing.T) {
	payee := testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	ef, err := tx.EFHex()
	if err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = paymentRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		if posts.Add(1) == 1 {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "STORED"})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		return recoveryHTTPResponse(462, "duplicate"), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: payee,
		ARCClient: txrelay.NewARCClient("http://direct-recovery.test", ""),
	})
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codePaymentSubmitUncertain {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}

	wrong := serveDirectRecovery(pg, "/status", ef, &runs)
	if wrong.Code != http.StatusPaymentRequired || codeOf(t, wrong) != codePaymentReplayed {
		t.Fatalf("different binding = %d %s", wrong.Code, wrong.Body.String())
	}
	if posts.Load() != 1 || runs.Load() != 0 {
		t.Fatalf("different binding submitted=%d ran=%d", posts.Load(), runs.Load())
	}

	recovered := serveDirectRecovery(pg, "/stats", ef, &runs)
	if recovered.Code != http.StatusOK || runs.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("recovery = %d %s; submitted=%d ran=%d", recovered.Code, recovered.Body.String(), posts.Load(), runs.Load())
	}
	replay := serveDirectRecovery(pg, "/stats", ef, &runs)
	if replay.Code != http.StatusPaymentRequired || codeOf(t, replay) != codePaymentReplayed || runs.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("second use = %d %s; submitted=%d ran=%d", replay.Code, replay.Body.String(), posts.Load(), runs.Load())
	}
}

func TestDirectDuplicateWithoutRecoveryUsesReplayRefusal(t *testing.T) {
	payee := testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	ef, err := tx.EFHex()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, kind, body string
		status           int
	}{
		{"ARC 462", txrelay.BroadcasterARC, "duplicate", 462},
		{"WhatsOnChain 257", txrelay.BroadcasterWhatsOnChain, `{"code":257}`, http.StatusBadRequest},
		{"Bitails minus 27", txrelay.BroadcasterBitails, `{"error":{"code":-27}}`, http.StatusCreated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			original := http.DefaultTransport
			http.DefaultTransport = paymentRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				if test.kind == txrelay.BroadcasterARC && request.Method == http.MethodGet {
					body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
					return recoveryHTTPResponse(http.StatusOK, string(body)), nil
				}
				return recoveryHTTPResponse(test.status, test.body), nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })
			arc := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{{
				Kind: test.kind, URL: "http://direct-duplicate.test",
			}})
			pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
			var runs atomic.Int32
			w := serveDirectRecovery(pg, "/stats", ef, &runs)
			if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codePaymentReplayed || runs.Load() != 0 {
				t.Fatalf("duplicate without recovery = %d %s; ran=%d", w.Code, w.Body.String(), runs.Load())
			}
		})
	}
}

func TestDirectUncertainDuplicateProbeMissRepeatsAnswer(t *testing.T) {
	payee := testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	ef, _ := tx.EFHex()
	var posts atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = paymentRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			return recoveryHTTPResponse(http.StatusNotFound, "not found"), nil
		}
		if posts.Add(1) == 1 {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "STORED"})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		return recoveryHTTPResponse(462, "duplicate"), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: payee,
		ARCClient: txrelay.NewARCClient("http://direct-unconfirmed.test", ""),
	})
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	second := serveDirectRecovery(pg, "/stats", ef, &runs)
	if second.Code != first.Code || second.Body.String() != first.Body.String() ||
		second.Header().Get("Retry-After") != first.Header().Get("Retry-After") || runs.Load() != 0 {
		t.Fatalf("first=%d %s second=%d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
}

func TestDirectUncertainRetryExactRejectedIsFinal(t *testing.T) {
	payee := testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	ef, _ := tx.EFHex()
	var posts atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = paymentRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "REJECTED"})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		submit := posts.Add(1)
		if submit == 1 {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "STORED"})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		if submit == 3 {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK", AlreadyKnown: true})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		return recoveryHTTPResponse(462, "duplicate"), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: payee,
		ARCClient: txrelay.NewARCClient("http://direct-rejected.test", ""),
	})
	var runs atomic.Int32
	if first := serveDirectRecovery(pg, "/stats", ef, &runs); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}
	rejected := serveDirectRecovery(pg, "/stats", ef, &runs)
	if rejected.Code != http.StatusPaymentRequired || codeOf(t, rejected) != codePaymentNotAccepted || runs.Load() != 0 {
		t.Fatalf("rejected verdict = %d %s", rejected.Code, rejected.Body.String())
	}
	replay := serveDirectRecovery(pg, "/stats", ef, &runs)
	if replay.Code != http.StatusPaymentRequired || codeOf(t, replay) != codePaymentReplayed || posts.Load() != 3 {
		t.Fatalf("post-rejection retry = %d %s; submits=%d", replay.Code, replay.Body.String(), posts.Load())
	}
}

func TestBRC121KeptDuplicateRecoveryRunsOnce(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	var submits atomic.Int32
	f.pg.brc121.submit = func(context.Context, *brc121Payment, bool) (*txrelay.ARCResponse, error) {
		if submits.Add(1) == 1 {
			return nil, errors.New("submission outcome unavailable")
		}
		return nil, &txrelay.ARCHTTPError{StatusCode: 462, Body: "duplicate"}
	}
	original := http.DefaultTransport
	probeSawJournal := false
	http.DefaultTransport = paymentRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		probeSawJournal = f.pg.brc121.journal.has(p.txid.String())
		txid := strings.TrimPrefix(request.URL.Path, "/v1/tx/")
		body, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
		return recoveryHTTPResponse(http.StatusOK, string(body)), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	f.pg.arcClient = txrelay.NewARCClient("http://brc121-recovery.test", "")

	first := f.serve(brc121Path, "10.0.0.1:1", headers)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codeBRC121PaymentKept || !f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}
	wrong := f.serve("/stats", "10.0.0.1:1", headers)
	if wrong.Code != http.StatusPaymentRequired || codeOf(t, wrong) != codeBRC121Replayed || submits.Load() != 1 || !f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatalf("different binding = %d %s; submits=%d", wrong.Code, wrong.Body.String(), submits.Load())
	}
	recovered := f.serve(brc121Path, "10.0.0.1:1", headers)
	if recovered.Code != http.StatusOK || !strings.Contains(recovered.Body.String(), "node-coverage=100") || !probeSawJournal {
		t.Fatalf("recovery = %d %s; probeSawJournal=%v", recovered.Code, recovered.Body.String(), probeSawJournal)
	}
	if f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatal("recorded recovery remained in the journal")
	}
	replay := f.serve(brc121Path, "10.0.0.1:1", headers)
	if replay.Code != http.StatusPaymentRequired || codeOf(t, replay) != codeBRC121Replayed {
		t.Fatalf("second use = %d %s", replay.Code, replay.Body.String())
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}
}

func TestBRC121DuplicateWithoutKeptRecordIsReplay(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	f.pg.brc121.submit = func(_ context.Context, p *brc121Payment, _ bool) (*txrelay.ARCResponse, error) {
		return &txrelay.ARCResponse{TxID: p.txid.String(), Status: "SEEN_ON_NETWORK", AlreadyKnown: true}, nil
	}
	w := f.serve(brc121Path, "10.0.0.1:1", headers)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed || f.journaled() != 0 {
		t.Fatalf("duplicate without kept record = %d %s; journal=%d", w.Code, w.Body.String(), f.journaled())
	}
}
