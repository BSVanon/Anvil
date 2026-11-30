package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func directK3Payment(t *testing.T) (payee, ef, txid string) {
	t.Helper()
	payee = testPayeeScript(t)
	tx := buildSignedDirectPaymentTx(t, payee, 100)
	var err error
	ef, err = tx.EFHex()
	if err != nil {
		t.Fatal(err)
	}
	return payee, ef, tx.TxID().String()
}

func statusResponse(txid, status string, height uint32) *http.Response {
	body, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: status, BlockHeight: height})
	return recoveryHTTPResponse(http.StatusOK, string(body))
}

func TestDirectDoubleSpendStaysUncertainWithAndWithoutRecovery(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "DOUBLE_SPEND_ATTEMPTED", 0), nil
		}
		return arcJSONResponse(t, r, "DOUBLE_SPEND_ATTEMPTED"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	second := serveDirectRecovery(pg, "/stats", ef, &runs)
	for i, got := range []*httptest.ResponseRecorder{first, second} {
		if got.Code != http.StatusServiceUnavailable || codeOf(t, got) != codePaymentSubmitUncertain || got.Header().Get("Retry-After") != "1" {
			t.Fatalf("answer %d = %d %s retry=%q", i+1, got.Code, got.Body.String(), got.Header().Get("Retry-After"))
		}
	}
	if runs.Load() != 0 {
		t.Fatalf("handler ran %d times", runs.Load())
	}
}

func TestDirectDoubleSpendExactRejectedIsFinal(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var posts atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "REJECTED", 0), nil
		}
		if posts.Add(1) == 1 {
			return statusResponse(txid, "STORED", 0), nil
		}
		return arcJSONResponse(t, r, "DOUBLE_SPEND_ATTEMPTED"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	if first := serveDirectRecovery(pg, "/stats", ef, &runs); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	w := serveDirectRecovery(pg, "/stats", ef, &runs)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codePaymentNotAccepted || runs.Load() != 0 {
		t.Fatalf("final double-spend verdict = %d %s; ran=%d", w.Code, w.Body.String(), runs.Load())
	}
}

func TestDirect462KnownWithoutRecoveryIsReplay(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	w := serveDirectRecovery(pg, "/stats", ef, &runs)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codePaymentReplayed || runs.Load() != 0 {
		t.Fatalf("known 462 = %d %s; ran=%d", w.Code, w.Body.String(), runs.Load())
	}
}

func TestDirectRetryRacingOriginalIsUncertain(t *testing.T) {
	payee, ef, _ := directK3Payment(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var posts atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			close(started)
			<-release
		}
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- serveDirectRecovery(pg, "/stats", ef, &runs) }()
	<-started
	racing := serveDirectRecovery(pg, "/stats", ef, &runs)
	if racing.Code != http.StatusServiceUnavailable || codeOf(t, racing) != codePaymentSubmitUncertain || racing.Header().Get("Retry-After") != "1" {
		t.Fatalf("racing retry = %d %s", racing.Code, racing.Body.String())
	}
	close(release)
	if first := <-firstDone; first.Code != http.StatusOK {
		t.Fatalf("original = %d %s", first.Code, first.Body.String())
	}
	different := serveDirectRecovery(pg, "/status", ef, &runs)
	if different.Code != http.StatusPaymentRequired || codeOf(t, different) != codePaymentReplayed || posts.Load() != 1 || runs.Load() != 1 {
		t.Fatalf("different binding = %d %s; posts=%d runs=%d", different.Code, different.Body.String(), posts.Load(), runs.Load())
	}
}

func TestDirectHeadersBehindRecoveryCanSucceed(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var posts atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		if posts.Add(1) == 1 {
			return statusResponse(txid, "MINED", 90), nil
		}
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc,
		HeaderTip: func() uint32 { return 100 }})
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codePaymentHeadersBehind {
		t.Fatalf("headers-behind answer = %d %s", first.Code, first.Body.String())
	}
	second := serveDirectRecovery(pg, "/stats", ef, &runs)
	if second.Code != http.StatusOK || runs.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("retry = %d %s; posts=%d runs=%d", second.Code, second.Body.String(), posts.Load(), runs.Load())
	}
}

func TestDirectBusyRecoveryRecordIsRetained(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var posts atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return recoveryHTTPResponse(http.StatusNotFound, "not found"), nil
		}
		if posts.Add(1) == 1 {
			return statusResponse(txid, "STORED", 0), nil
		}
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	if first := serveDirectRecovery(pg, "/stats", ef, &runs); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	for i := 0; i < maxDirectPaymentSubmits; i++ {
		directPaymentSubmitSlots <- struct{}{}
	}
	busy := serveDirectRecovery(pg, "/stats", ef, &runs)
	for i := 0; i < maxDirectPaymentSubmits; i++ {
		<-directPaymentSubmitSlots
	}
	if busy.Code != http.StatusServiceUnavailable || codeOf(t, busy) != codeDirectPaymentBusy {
		t.Fatalf("busy retry = %d %s", busy.Code, busy.Body.String())
	}
	// Admission happens before decoding, so the busy request cannot replace the
	// txid-keyed recovery answer saved by the first attempt.
	again := serveDirectRecovery(pg, "/stats", ef, &runs)
	if again.Code != http.StatusServiceUnavailable || codeOf(t, again) != codePaymentSubmitUncertain || runs.Load() != 0 {
		t.Fatalf("post-busy retry = %d %s; ran=%d", again.Code, again.Body.String(), runs.Load())
	}
}

func TestDirectRecoveryConclusive465IsCoded(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var posts, gets atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		submit := posts.Add(1)
		if submit == 1 {
			return statusResponse(txid, "STORED", 0), nil
		}
		if submit == 3 {
			body, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK", AlreadyKnown: true})
			return recoveryHTTPResponse(http.StatusOK, string(body)), nil
		}
		return recoveryHTTPResponse(465, "insufficient fee"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	if first := serveDirectRecovery(pg, "/stats", ef, &runs); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	refused := serveDirectRecovery(pg, "/stats", ef, &runs)
	if refused.Code != http.StatusPaymentRequired || codeOf(t, refused) != codePaymentNotAccepted || runs.Load() != 0 {
		t.Fatalf("465 recovery = %d %s; ran=%d", refused.Code, refused.Body.String(), runs.Load())
	}
	replay := serveDirectRecovery(pg, "/stats", ef, &runs)
	if replay.Code != http.StatusPaymentRequired || codeOf(t, replay) != codePaymentReplayed || gets.Load() != 0 {
		t.Fatalf("post-465 duplicate = %d %s; probes=%d", replay.Code, replay.Body.String(), gets.Load())
	}
	fresh := serveDirectRecovery(NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc}), "/stats", ef, &runs)
	if fresh.Code != http.StatusPaymentRequired || strings.Contains(fresh.Body.String(), `"code"`) {
		t.Fatalf("first-use 465 changed = %d %s", fresh.Code, fresh.Body.String())
	}
}

func TestDirectDuplicateAfterRestartUsesReplayRefusal(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var duplicate atomic.Bool
	usePaymentTransport(t, func(*http.Request) (*http.Response, error) {
		if duplicate.Load() {
			return recoveryHTTPResponse(http.StatusBadRequest, `{"code":257}`), nil
		}
		body, _ := json.Marshal(txid)
		return recoveryHTTPResponse(http.StatusOK, string(body)), nil
	})
	newGate := func() *PaymentGate {
		arc := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{{Kind: txrelay.BroadcasterWhatsOnChain, URL: "http://woc.invalid"}})
		return NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	}
	var runs atomic.Int32
	if first := serveDirectRecovery(newGate(), "/stats", ef, &runs); first.Code != http.StatusOK {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	duplicate.Store(true)
	restarted := serveDirectRecovery(newGate(), "/stats", ef, &runs)
	if restarted.Code != http.StatusPaymentRequired || codeOf(t, restarted) != codePaymentReplayed || runs.Load() != 1 || !strings.Contains(restarted.Body.String(), codePaymentReplayed) {
		t.Fatalf("restart duplicate = %d %s; runs=%d", restarted.Code, restarted.Body.String(), runs.Load())
	}
}
