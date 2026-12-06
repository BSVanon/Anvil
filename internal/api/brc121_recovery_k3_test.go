package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func TestBRC121DoubleSpendStaysKeptWithAndWithoutRecovery(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	f.pg.arcClient = usePaymentTransport(t, func(*http.Request) (*http.Response, error) {
		return statusResponse(p.txid.String(), "DOUBLE_SPEND_ATTEMPTED", 0), nil
	})
	f.arc.answer("DOUBLE_SPEND_ATTEMPTED", 0)
	first := f.serve(brc121Path, "10.0.0.1:1", headers)
	second := f.serve(brc121Path, "10.0.0.1:1", headers)
	for i, got := range []*httptest.ResponseRecorder{first, second} {
		if got.Code != http.StatusServiceUnavailable || codeOf(t, got) != codeBRC121PaymentKept || got.Header().Get("Retry-After") != "1" {
			t.Fatalf("answer %d = %d %s", i+1, got.Code, got.Body.String())
		}
	}
	if f.journaled() != 1 {
		t.Fatalf("kept entries = %d, want 1", f.journaled())
	}
}

func TestBRC121DoubleSpendExactRejectedIsFinal(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	f.arc.answer("STORED", 0)
	f.pg.arcClient = usePaymentTransport(t, func(*http.Request) (*http.Response, error) {
		return statusResponse(p.txid.String(), "REJECTED", 0), nil
	})
	if first := f.serve(brc121Path, "10.0.0.1:1", headers); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	f.arc.answer("DOUBLE_SPEND_ATTEMPTED", 0)
	w := f.serve(brc121Path, "10.0.0.1:1", headers)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121NotAccepted || f.journaled() != 0 {
		t.Fatalf("final double-spend verdict = %d %s; journal=%d", w.Code, w.Body.String(), f.journaled())
	}
}

func TestBRC121462UnknownKeptRecoveryStaysKept(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	var submits atomic.Int32
	f.pg.brc121.submit = func(context.Context, *brc121Payment, bool) (*txrelay.ARCResponse, error) {
		if submits.Add(1) == 1 {
			return nil, errors.New("submission outcome unavailable")
		}
		return nil, &txrelay.ARCHTTPError{StatusCode: 462, Body: "inputs missing or spent"}
	}
	f.pg.arcClient = usePaymentTransport(t, func(*http.Request) (*http.Response, error) {
		return recoveryHTTPResponse(http.StatusNotFound, "not found"), nil
	})
	if first := f.serve(brc121Path, "10.0.0.1:1", headers); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	second := f.serve(brc121Path, "10.0.0.1:1", headers)
	if second.Code != http.StatusServiceUnavailable || codeOf(t, second) != codeBRC121PaymentKept || f.journaled() != 1 {
		t.Fatalf("unknown 462 retry = %d %s; journal=%d", second.Code, second.Body.String(), f.journaled())
	}
}

func TestBRC121462KnownWithoutRecoveryIsReplay(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	f.arc.answer("", 462)
	f.pg.arcClient = usePaymentTransport(t, func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(txrelay.ARCResponse{TxID: p.txid.String(), Status: "SEEN_ON_NETWORK"})
		return recoveryHTTPResponse(http.StatusOK, string(body)), nil
	})
	w := f.serve(brc121Path, "10.0.0.1:1", headers)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed || f.journaled() != 0 {
		t.Fatalf("known 462 = %d %s; journal=%d", w.Code, w.Body.String(), f.journaled())
	}
}

func TestBRC121RecordedBeforeHandlerCanRetryAfterCrash(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	req := httptest.NewRequest(http.MethodGet, brc121Path, nil)
	req.RemoteAddr = "10.0.0.1:1"
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	clientKey := f.pg.clientKeyFor(req)
	// The delete is the last step before service (spec S1): a failed delete
	// stands for the stop between the wallet record and the delete.
	f.pg.brc121.removeJournalEntry = func(string) (bool, error) { return false, errors.New("stopped before the delete") }
	receipt, err := f.pg.acceptBRC121(req.Context(), req.Header, 100, sha256.Sum256([]byte(clientKey)), paymentRequestBinding(req))
	p := &brc121Payment{}
	if perr := p.readBRC121BEEF(headers[headerBRC121Beef], 100); perr != nil {
		t.Fatal(perr)
	}
	receipt = &X402Receipt{TxID: p.txid.String()}
	if err == nil || !f.pg.brc121.journal.has(receipt.TxID) {
		t.Fatalf("record-before-handler = %+v, %v", receipt, err)
	}
	f.pg.brc121.removeJournalEntry = nil
	if internalizes, held := f.wallet.recorded(); internalizes != 1 || held != 1 {
		t.Fatalf("wallet state = internalizes %d held %d", internalizes, held)
	}

	// Simulate the process dying before serveBRC121 invokes the handler: only
	// in-memory replay state is lost; the synced journal and wallet survive.
	f.pg.replays = newPaymentReplaySet(directPaymentReplayWindow, directPaymentReplayCapacity, f.pg.brc121.now)
	retried := f.serve(brc121Path, "10.0.0.1:1", headers)
	if retried.Code != http.StatusOK || !strings.Contains(retried.Body.String(), "node-coverage=100") || f.pg.brc121.journal.has(receipt.TxID) {
		t.Fatalf("crash retry = %d %s; journal remains=%v", retried.Code, retried.Body.String(), f.pg.brc121.journal.has(receipt.TxID))
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}
}

func TestBRC121SweepStartsAfterRetryWindow(t *testing.T) {
	if brc121SweepMinAge <= brc121Window {
		t.Fatalf("sweep minimum age %s must exceed retry window %s", brc121SweepMinAge, brc121Window)
	}
}
