package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectPaymentReplayOpenFailureRefusesBeforeARC(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, directPaymentReplayStoreDir), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: root,
	})
	defer pg.close()
	w := serveReplayFailurePayment(t, pg, signedEFPaying(t, paidOut{testPayeeScript(t), 100}))
	assertReplayUnavailableResponse(t, w)
	if submits.Load() != 0 {
		t.Fatalf("ARC submits = %d, want 0", submits.Load())
	}
}

func TestDirectPaymentReplayAppendFailureRecoversAndSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	var logs bytes.Buffer
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	newGate := func(logger *slog.Logger) *PaymentGate {
		return NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc,
			DataDir: root, Logger: logger,
		})
	}
	pg := newGate(slog.New(slog.NewTextHandler(&logs, nil)))
	if err := pg.replayStore.lockAppend(); err != nil {
		t.Fatal(err)
	}
	pg.replayStore.appendWriter = func(*os.File, []byte) error { return errors.New("forced append failure") }
	pg.replayStore.unlockAppend()
	first := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	runs := 0
	if w := serveReplayFailurePayment(t, pg, first, &runs); w.Code != http.StatusNoContent {
		t.Fatalf("paid request after append failure = %d %s", w.Code, w.Body.String())
	}
	second := signedEFPaying(t, paidOut{testPayeeScript(t), 101})
	assertReplayUnavailableResponse(t, serveReplayFailurePayment(t, pg, second, &runs))
	if runs != 1 {
		t.Fatalf("protected handler runs = %d, want exactly 1", runs)
	}
	if submits.Load() != 1 {
		t.Fatalf("ARC submits after unavailable refusal = %d, want 1", submits.Load())
	}
	pg.replayCounts.mu.Lock()
	failures := pg.replayCounts.writeFailures
	pg.replayCounts.mu.Unlock()
	if failures != 1 || strings.Count(logs.String(), "direct-payment replay record write failed") != 1 {
		t.Fatalf("write failures=%d logs=%q, want one count and warning", failures, logs.String())
	}
	if got := logs.String(); !strings.Contains(got, "error_class=other") ||
		strings.Contains(got, "txid=") || strings.Contains(got, "forced append failure") {
		t.Errorf("unexpected replay write diagnostic: %s", got)
	}
	if err := pg.replayStore.lockAppend(); err != nil {
		t.Fatal(err)
	}
	pg.replayStore.appendWriter = nil
	pg.replayStore.unlockAppend()
	pg.maintainPaymentReplays(time.Now().Add(directPaymentReplayRetryEvery))
	if pg.paymentReplayState() != paymentReplayAvailable {
		t.Fatal("the minute recovery rewrite did not make replay protection available")
	}
	pg.close()

	reopened := newGate(slog.Default())
	defer reopened.close()
	w := serveReplayFailurePayment(t, reopened, first, &runs)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codePaymentReplayed {
		t.Fatalf("reopened first txid = %d %s, want 402 %s", w.Code, w.Body.String(), codePaymentReplayed)
	}
	if submits.Load() != 1 {
		t.Fatalf("replayed txid reached ARC: submits=%d", submits.Load())
	}
	if runs != 1 {
		t.Fatalf("protected handler ran again after recovery/reopen: runs=%d", runs)
	}
}

func TestDirectPaymentReplayHungAppendReturnsByDeadline(t *testing.T) {
	previous := directPaymentReplayAppendTimeout
	directPaymentReplayAppendTimeout = 50 * time.Millisecond
	t.Cleanup(func() { directPaymentReplayAppendTimeout = previous })
	root := t.TempDir()
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: root,
	})
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if err := pg.replayStore.lockAppend(); err != nil {
		t.Fatal(err)
	}
	pg.replayStore.appendWriter = func(file *os.File, raw []byte) error {
		close(entered)
		<-release
		defer close(finished)
		return appendPaymentReplayRecord(file, raw)
	}
	pg.replayStore.unlockAppend()
	start := time.Now()
	w := serveReplayFailurePayment(t, pg, signedEFPaying(t, paidOut{testPayeeScript(t), 100}))
	elapsed := time.Since(start)
	if w.Code != http.StatusNoContent {
		t.Fatalf("paid request with hung append = %d %s", w.Code, w.Body.String())
	}
	if elapsed > directPaymentReplayAppendTimeout+time.Second {
		t.Fatalf("hung append returned after %s, deadline %s plus 1s slack", elapsed, directPaymentReplayAppendTimeout)
	}
	<-entered
	if pg.paymentReplayState() != paymentReplayUnavailable {
		t.Fatal("hung append did not make replay protection unavailable")
	}
	close(release)
	<-finished
	pg.close()
}

func TestDirectPaymentReplayCloseWaitsForClaimAndRefusesNewClaim(t *testing.T) {
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	newGate := func() *PaymentGate {
		return NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc, DataDir: root,
		})
	}
	pg := newGate()
	first := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
	firstResult := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstResult <- serveReplayFailurePayment(t, pg, first) }()
	<-started
	closed := make(chan struct{})
	go func() { pg.close(); close(closed) }()
	waitForReplayState(t, pg, paymentReplayClosing)
	second := signedEFPaying(t, paidOut{testPayeeScript(t), 101})
	assertReplayUnavailableResponse(t, serveReplayFailurePayment(t, pg, second))
	if submits.Load() != 1 {
		t.Fatalf("claim after Close reached ARC: submits=%d", submits.Load())
	}
	close(release)
	if w := <-firstResult; w.Code != http.StatusNoContent {
		t.Fatalf("in-flight paid claim = %d %s", w.Code, w.Body.String())
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after the in-flight claim")
	}
	reopened := newGate()
	defer reopened.close()
	w := serveReplayFailurePayment(t, reopened, first)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codePaymentReplayed {
		t.Fatalf("in-flight claim was not durable after reopen: %d %s", w.Code, w.Body.String())
	}
}

func serveReplayFailurePayment(t *testing.T, pg *PaymentGate, payment string, runs ...*int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/paid", nil)
	req.Header.Set(HeaderBSVPayment, payment)
	w := httptest.NewRecorder()
	pg.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		if len(runs) > 0 {
			(*runs[0])++
		}
		w.WriteHeader(http.StatusNoContent)
	})(w, req)
	return w
}

func assertReplayUnavailableResponse(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	wantDescription := "direct payment rejected: " + paymentReplayUnavailableMessage
	var body codedError
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode unavailable response: %v: %s", err, w.Body.String())
	}
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "60" ||
		body != (codedError{Status: "error", Code: codePaymentReplayFull, Description: wantDescription, Error: wantDescription}) {
		t.Fatalf("unavailable response = %d retry=%q body=%+v", w.Code, w.Header().Get("Retry-After"), body)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &shape); err != nil || len(shape) != 4 {
		t.Fatalf("unavailable JSON shape = %v err=%v", shape, err)
	}
}

func waitForReplayState(t *testing.T, pg *PaymentGate, want paymentReplayState) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if pg.paymentReplayState() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("replay state = %d, want %d", pg.paymentReplayState(), want)
}
