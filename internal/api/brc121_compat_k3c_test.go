package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestBRC121BindingMismatchKeepsWrongKeyPrecedence(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	f.arc.answer("STORED", 0)
	first := f.serve("/stats", "10.0.0.1:1", headers)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codeBRC121PaymentKept {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}

	other, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	retried := f.serve("/status", "10.0.0.2:1", withHeader(headers, headerBRC121Sender, other.PubKey().ToDERHex()))
	description := "BRC-121 payment refused: output 0 does not pay the key this node derives for x-bsv-sender, x-bsv-nonce and x-bsv-time"
	wantBody := `{"status":"error","code":"ERR_BRC121_WRONG_KEY","description":"` + description + `","error":"` + description + `"}` + "\n"
	if retried.Code != http.StatusPaymentRequired || retried.Body.String() != wantBody || retried.Header().Get("Retry-After") != "" {
		t.Fatalf("wrong-key retry = %d %q Retry-After=%q", retried.Code, retried.Body.String(), retried.Header().Get("Retry-After"))
	}
}

func TestBRC121ReleasedJournalEntryRecoversAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	raw, err := f.pg.brc121.journal.db.Get(append(append([]byte{}, brc121EntryPrefix...), entry.TxID...), nil)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"binding"`)) || bytes.Contains(raw, []byte(`"price"`)) {
		t.Fatalf("released journal fixture has v3.8 fields: %s", raw)
	}
	reopenBRC121Journal(t, f)

	f.arc.answer("SEEN_ON_NETWORK", 0)
	retried := f.serve("/stats", "10.0.0.1:1", headers)
	if retried.Code != http.StatusOK || retried.Body.String() != "node-coverage=100" || f.pg.brc121.journal.has(entry.TxID) {
		t.Fatalf("released-entry retry = %d %s; still kept=%v", retried.Code, retried.Body.String(), f.pg.brc121.journal.has(entry.TxID))
	}
}

func TestBRC121CurrentJournalEntryEnforcesBindingAndPriceAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	entry.Binding = paymentRequestBinding(httptest.NewRequest(http.MethodGet, "/stats", nil))
	entry.Price = 100
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	reopenBRC121Journal(t, f)

	mismatch := f.serve("/status", "10.0.0.1:1", headers)
	if mismatch.Code != http.StatusPaymentRequired || codeOf(t, mismatch) != codeBRC121Replayed {
		t.Fatalf("binding mismatch = %d %s", mismatch.Code, mismatch.Body.String())
	}

	f.pg.priceSats = 200
	f.arc.answer("SEEN_ON_NETWORK", 0)
	retried := f.serve("/stats", "10.0.0.1:1", headers)
	if retried.Code != http.StatusOK || retried.Body.String() != "node-coverage=100" {
		t.Fatalf("recorded-price retry = %d %s", retried.Code, retried.Body.String())
	}
}

func TestBRC121ReleasedJournalWalletHeldRefusesAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	reopenBRC121Journal(t, f)
	holdBRC121WalletTx(f, entry.TxID)

	w, calls := serveBRC121WithCalls(f, "/stats", headers)
	assertBRC121WalletReplay(t, w, entry.TxID, calls, f.pg.brc121.journal.has(entry.TxID))
}

func TestBRC121ReleasedJournalWalletHeldDifferentBindingRefusesAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	reopenBRC121Journal(t, f)
	holdBRC121WalletTx(f, entry.TxID)

	w, calls := serveBRC121WithCalls(f, "/status", headers)
	assertBRC121WalletReplay(t, w, entry.TxID, calls, f.pg.brc121.journal.has(entry.TxID))
}

func TestBRC121JournalMarkedRecordingRecoversOnceAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	entry.Binding = paymentRequestBinding(httptest.NewRequest(http.MethodGet, "/stats", nil))
	entry.Price = 100
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	if err := f.pg.brc121.journal.markRecording(entry.TxID); err != nil {
		t.Fatal(err)
	}
	reopenBRC121Journal(t, f)
	holdBRC121WalletTx(f, entry.TxID)

	first, calls := serveBRC121WithCalls(f, "/stats", headers)
	if first.Code != http.StatusNoContent || calls != 1 || f.pg.brc121.journal.has(entry.TxID) {
		t.Fatalf("current-format crash retry = %d; calls=%d; still kept=%v", first.Code, calls, f.pg.brc121.journal.has(entry.TxID))
	}
	second, calls := serveBRC121WithCalls(f, "/stats", headers)
	if second.Code != http.StatusPaymentRequired || codeOf(t, second) != codeBRC121Replayed || calls != 0 {
		t.Fatalf("second current-format retry = %d %s; calls=%d", second.Code, second.Body.String(), calls)
	}
}

func TestBRC121OldBoundJournalWalletHeldRefusesAfterReopen(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	entry := brc121JournalEntryFromHeaders(t, f, "/stats", headers)
	entry.Binding = paymentRequestBinding(httptest.NewRequest(http.MethodGet, "/stats", nil))
	entry.Price = 100
	if _, err := f.pg.brc121.journal.add(entry); err != nil {
		t.Fatal(err)
	}
	reopenBRC121Journal(t, f)
	holdBRC121WalletTx(f, entry.TxID)

	w, calls := serveBRC121WithCalls(f, "/stats", headers)
	assertBRC121WalletReplay(t, w, entry.TxID, calls, f.pg.brc121.journal.has(entry.TxID))
}

func holdBRC121WalletTx(f *brc121Fix, txid string) {
	f.wallet.mu.Lock()
	defer f.wallet.mu.Unlock()
	f.wallet.held[txid] = true
}

func serveBRC121WithCalls(f *brc121Fix, path string, headers map[string]string) (*httptest.ResponseRecorder, int) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "10.0.0.1:1"
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	calls := 0
	f.pg.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	})(w, req)
	return w, calls
}

func assertBRC121WalletReplay(t *testing.T, w *httptest.ResponseRecorder, txid string, calls int, kept bool) {
	t.Helper()
	description := "BRC-121 payment refused: payment " + txid + " is already in the node wallet"
	want := `{"status":"error","code":"ERR_BRC121_REPLAYED","description":"` + description + `","error":"` + description + `"}` + "\n"
	if w.Code != http.StatusPaymentRequired || w.Body.String() != want || calls != 0 || kept {
		t.Fatalf("wallet-held retry = %d %q; calls=%d; still kept=%v", w.Code, w.Body.String(), calls, kept)
	}
}

func brc121JournalEntryFromHeaders(t *testing.T, f *brc121Fix, path string, headers map[string]string) *brc121Entry {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	p, beef, err := readBRC121Headers(req.Header, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.decodeBRC121BEEF(beef); err != nil {
		t.Fatal(err)
	}
	return &brc121Entry{
		TxID: p.txid.String(), Vout: p.vout, Nonce: p.nonce, Time: p.time,
		Sender: p.sender.ToDERHex(), Satoshis: p.sats, BEEF: p.atomic, Kept: f.now.Unix(),
	}
}

func reopenBRC121Journal(t *testing.T, f *brc121Fix) {
	t.Helper()
	if err := f.pg.brc121.journal.close(); err != nil {
		t.Fatal(err)
	}
	journal, err := openBRC121Journal(filepath.Join(f.dir, "brc121-journal"))
	if err != nil {
		t.Fatal(err)
	}
	f.pg.brc121.journal = journal
}
