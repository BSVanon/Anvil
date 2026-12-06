package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serveWith sends GET brc121Path with headers through the gate to handler.
func (f *brc121Fix) serveWith(headers map[string]string, handler http.HandlerFunc) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, brc121Path, nil)
	req.RemoteAddr = "10.0.0.1:1"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.pg.Middleware(handler)(w, req)
	return w
}

// A stop after the paid handler's first side effect leaves no journal entry,
// so the same transaction cannot recover and pay for a second service, after
// a restart too (BRC-121 section 5 step 5).
func TestBRC121PaymentUsedBeforeServiceSurvivesRestart(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	services := 0
	func() {
		defer func() { _ = recover() }()
		f.serveWith(headers, func(http.ResponseWriter, *http.Request) {
			services++
			panic("process stopped after the first side effect")
		})
	}()
	if services != 1 || f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatalf("services=%d, journal entry kept=%v; the payment must be used before service", services, f.pg.brc121.journal.has(p.txid.String()))
	}
	f.reopen(t)
	w := f.serveWith(headers, func(w http.ResponseWriter, _ *http.Request) {
		services++
		w.WriteHeader(http.StatusOK)
	})
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed || services != 1 {
		t.Fatalf("one BRC-121 payment served twice across restart; replay status=%d %s services=%d", w.Code, w.Body.String(), services)
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}
}

// A stop between the wallet record and the journal delete: the retry is
// served exactly once, and a second retry is a replay.
func TestBRC121StopBetweenRecordAndDeleteServesOnce(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	f.pg.brc121.removeJournalEntry = func(string) (bool, error) { panic("process stopped before the delete") }
	services := 0
	handler := func(w http.ResponseWriter, _ *http.Request) { services++; w.WriteHeader(http.StatusOK) }
	func() {
		defer func() { _ = recover() }()
		f.serveWith(headers, handler)
	}()
	if services != 0 {
		t.Fatalf("handler ran %d times before the payment was marked used", services)
	}
	f.reopen(t)
	if w := f.serveWith(headers, handler); w.Code != http.StatusOK || services != 1 {
		t.Fatalf("recovery retry = %d %s services=%d", w.Code, w.Body.String(), services)
	}
	if w := f.serveWith(headers, handler); w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed || services != 1 {
		t.Fatalf("second retry = %d %s services=%d", w.Code, w.Body.String(), services)
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}
}

// A failed delete answers 503 and does not run the handler; the entry stays
// and the retry is served once.
func TestBRC121FailedDeleteRefusesBeforeServiceThenRetryServesOnce(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	failing := true
	real := f.pg.brc121.journal.remove
	f.pg.brc121.removeJournalEntry = func(txid string) (bool, error) {
		if failing {
			return false, errors.New("injected delete failure")
		}
		return real(txid)
	}
	services := 0
	handler := func(w http.ResponseWriter, _ *http.Request) { services++; w.WriteHeader(http.StatusOK) }
	w := f.serveWith(headers, handler)
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept || services != 0 ||
		!strings.Contains(w.Body.String(), "do not pay again") || !f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatalf("failed delete = %d %s services=%d kept=%v", w.Code, w.Body.String(), services, f.pg.brc121.journal.has(p.txid.String()))
	}
	failing = false
	if w := f.serveWith(headers, handler); w.Code != http.StatusOK || services != 1 || f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatalf("retry = %d %s services=%d", w.Code, w.Body.String(), services)
	}
	if w := f.serveWith(headers, handler); w.Code != http.StatusPaymentRequired || services != 1 {
		t.Fatalf("third = %d %s services=%d", w.Code, w.Body.String(), services)
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}
}
