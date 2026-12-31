package api

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func servePaidResultTest(pg *PaymentGate, store *paidResultStore, method, path, body string, headers map[string]string,
	window time.Duration, next http.HandlerFunc) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	if window > 0 {
		req = store.beginPaidResult(req, window)
		if replayPaidResult(w, req, nil) {
			return w
		}
	}
	pg.Middleware(next)(w, req)
	return w
}

func assertPaidResultEqual(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || got.Body.String() != want.Body.String() ||
		!reflect.DeepEqual(got.Result().Header, want.Result().Header) {
		t.Fatalf("response differs from original: %d vs %d", got.Code, want.Code)
	}
}

func TestPaidResultBRC121AfterTimestampWindowAndRestart(t *testing.T) {
	f := newBRC121Fix(t, 100)
	store := openPaidResults(f.dir, slog.Default())
	payment := f.payment(t, 100, brc121Pay{})
	runs := 0
	next := func(w http.ResponseWriter, _ *http.Request) {
		runs++
		w.Header().Set("Location", "/result")
		writeJSON(w, http.StatusCreated, map[string]string{"status": "success"})
	}
	post := func(body string) *httptest.ResponseRecorder {
		return servePaidResultTest(f.pg, store, http.MethodPost, "/renew", body, payment, time.Hour, next)
	}
	first := post("one")
	if first.Code != http.StatusCreated || first.Header().Get(HeaderX402Receipt) == "" {
		t.Fatalf("initial paid result = %d", first.Code)
	}
	if got := post("two"); got.Code != http.StatusPaymentRequired || codeOf(t, got) != codeBRC121Replayed {
		t.Fatalf("different body = %d %s", got.Code, codeOf(t, got))
	}
	f.now = f.now.Add(time.Minute)
	f.reopen(t)
	store = openPaidResults(f.dir, slog.Default())
	payment[headerBRC121Sender] = strings.ToUpper(payment[headerBRC121Sender])
	assertPaidResultEqual(t, post("one"), first)
	f.pg.close()
	f.pg = NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: f.pg.payeeScriptHex, DataDir: f.dir})
	t.Cleanup(f.pg.close)
	store = openPaidResults(f.dir, slog.Default())
	assertPaidResultEqual(t, post("one"), first)
	inserts, held := f.wallet.recorded()
	if runs != 1 || inserts != 1 || held != 1 || f.arc.calls.Load() != 1 {
		t.Fatalf("handler=%d, insertions=%d, transactions=%d, ARC submits=%d", runs, inserts, held, f.arc.calls.Load())
	}
}

func TestPaidResultDirectAndNonOptedBaseGolden(t *testing.T) {
	payee, ef, _ := directK3Payment(t)
	var submits atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submits.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	dir := t.TempDir()
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc, DataDir: dir})
	t.Cleanup(pg.close)
	store := openPaidResults(dir, slog.Default())
	payment := map[string]string{HeaderBSVPayment: ef, headerChannelID: "ignored"}
	runs := 0
	handler := func(w http.ResponseWriter, _ *http.Request) {
		runs++
		writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
	}
	post := func(method, path, body string, window time.Duration) *httptest.ResponseRecorder {
		return servePaidResultTest(pg, store, method, path, body, payment, window, handler)
	}
	first := post(http.MethodPost, "/upload", "request", time.Hour)
	if first.Code != http.StatusOK || first.Header().Get(HeaderX402Receipt) == "" {
		t.Fatalf("first paid response = %d %s", first.Code, first.Body.String())
	}
	assertPaidResultEqual(t, post(http.MethodPost, "/upload", "request", time.Hour), first)
	decoded, err := hex.DecodeString(ef)
	if err != nil {
		t.Fatal(err)
	}
	payment[HeaderBSVPayment] = base64.StdEncoding.EncodeToString(decoded)
	delete(payment, headerChannelID)
	assertPaidResultEqual(t, post(http.MethodPost, "/upload", "request", time.Hour), first)
	payment[HeaderBSVPayment] = signedEFPaying(t, paidOut{script: payee, sats: 1})
	if got := post(http.MethodPost, "/upload", "request", time.Hour); got.Code != http.StatusPaymentRequired {
		t.Fatalf("different transaction = %d %s", got.Code, got.Body.String())
	}
	payment[HeaderBSVPayment] = ef

	// The base direct-payment refusal is a coded 402, including on a route
	// which has never opted in. Freeze the body, headers and status.
	// GR3 keeps the replay response fixed and omits the payment txid.
	message := "direct payment rejected: payment transaction was already used: one transaction pays for one request"
	body := fmt.Sprintf("{\"status\":\"error\",\"code\":\"ERR_PAYMENT_REPLAYED\",\"description\":%q,\"error\":%q}\n", message, message)
	assertGolden := func(w *httptest.ResponseRecorder) {
		t.Helper()
		header := http.Header{"Content-Type": {"application/json"}}
		if w.Code != http.StatusPaymentRequired || w.Body.String() != body || !reflect.DeepEqual(w.Result().Header, header) {
			t.Fatalf("base refusal differs: %d %s", w.Code, w.Body.String())
		}
	}
	assertGolden(post(http.MethodPost, "/other", "request", 0))
	assertGolden(post(http.MethodPost, "/renew", "request", time.Hour))
	assertGolden(post(http.MethodPut, "/upload", "request", time.Hour))
	assertGolden(post(http.MethodPost, "/upload", "changed", time.Hour))

	key, _ := paidResultCredential(func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/upload", nil)
		r.Header.Set(HeaderBSVPayment, ef)
		return r
	}(), paymentMethodDirect)
	s := store
	s.mu.Lock()
	expires := s.entries[key].expires
	s.mu.Unlock()
	if expires.IsZero() {
		t.Fatal("result missing from the TTL index")
	}
	s.prune(expires)
	if _, err := os.Stat(filepath.Join(s.dir, key+".json")); !os.IsNotExist(err) {
		t.Fatalf("result file survives TTL: %v", err)
	}
	assertGolden(post(http.MethodPost, "/upload", "request", time.Hour))
	if runs != 1 || submits.Load() != 1 {
		t.Fatalf("handler=%d, ARC submits=%d", runs, submits.Load())
	}
}

func TestPaidResultStoreBoundsAndRefusals(t *testing.T) {
	for _, bound := range []string{"count", "bytes", "refusal"} {
		t.Run(bound, func(t *testing.T) {
			payee, ef, _ := directK3Payment(t)
			dir := t.TempDir()
			pg := NewPaymentGate(PaymentGateConfig{
				PriceSats: 100, PayeeScriptHex: payee, ARCClient: mockARCServer(t), DataDir: dir,
			})
			t.Cleanup(pg.close)
			store := openPaidResults(dir, slog.Default())
			store.mu.Lock()
			switch bound {
			case "count":
				store.maxCount = 1
			case "bytes":
				store.maxBytes = 1
			}
			store.mu.Unlock()
			paid := func(payment string, status int) *httptest.ResponseRecorder {
				return servePaidResultTest(pg, store, http.MethodPost, "/upload", "request",
					map[string]string{HeaderBSVPayment: payment}, time.Hour,
					func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, status, map[string]string{"status": http.StatusText(status)})
					})
			}
			files := func() []os.DirEntry {
				t.Helper()
				files, err := os.ReadDir(store.dir)
				if err != nil {
					t.Fatal(err)
				}
				return files
			}
			wantStatus := http.StatusOK
			if bound == "count" {
				if first := paid(ef, http.StatusOK); first.Code != http.StatusOK {
					t.Fatalf("fill store = %d", first.Code)
				}
				ef = signedEFPaying(t, paidOut{script: payee, sats: 100})
			} else if bound == "refusal" {
				wantStatus = http.StatusInsufficientStorage
			}
			if got := paid(ef, wantStatus); got.Code != wantStatus {
				t.Fatalf("service = %d, want %d", got.Code, wantStatus)
			}
			saved := files()
			if bound == "count" {
				if len(saved) != 1 {
					t.Fatalf("count bound left %d files", len(saved))
				}
				info, err := saved[0].Info()
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatal("result file does not have mode 0600")
				}
			} else if len(saved) != 0 {
				t.Fatal("a refusal or result over the byte bound was saved")
			}
			if got := paid(ef, http.StatusOK); got.Code != http.StatusPaymentRequired || codeOf(t, got) != codePaymentReplayed {
				t.Fatalf("skipped result = %d %s", got.Code, codeOf(t, got))
			}
		})
	}
}

func TestPaidResultMonotonicWindowAfterClockStep(t *testing.T) {
	const window = time.Hour
	key := strings.Repeat("ab", 32)
	txid := key
	binding := paidResultBinding{Method: http.MethodPost, Path: "/renew"}
	t.Run("forward during runtime", func(t *testing.T) {
		now := time.Now()
		store := openPaidResults(t.TempDir(), slog.Default())
		store.now = func() time.Time { return now }
		deadline := now.Add(window)
		// The disk timestamp comes from the old wall clock, two hours
		// behind, while the running process retains its monotonic deadline.
		oldWall := now.Round(0).Add(-2 * window)
		store.save(key, paidResult{
			TxID: txid, Binding: binding, Window: window, Expires: oldWall.Add(window), Status: http.StatusOK,
		}, deadline)
		now = now.Add(time.Minute)
		if _, ok := store.find(key, txid, binding); !ok {
			t.Fatal("forward step hid a live result")
		}
		now = deadline
		if _, ok := store.find(key, txid, binding); ok {
			t.Fatal("result survived its monotonic deadline")
		}
	})
	t.Run("backward before restart", func(t *testing.T) {
		dir := t.TempDir()
		store := openPaidResults(dir, slog.Default())
		deadline := time.Now().Add(window)
		store.save(key, paidResult{
			TxID: txid, Binding: binding, Window: window, Expires: deadline, Status: http.StatusOK,
		}, deadline)
		loadTime := deadline.Add(-3 * window)
		now := loadTime
		reopened := &paidResultStore{
			dir: store.dir, logger: store.logger, entries: make(map[string]paidResultEntry),
			maxCount: store.maxCount, maxBytes: store.maxBytes, now: func() time.Time { return now },
		}
		if err := reopened.load(dir, loadTime); err != nil {
			t.Fatal(err)
		}
		now = loadTime.Add(window - time.Second)
		if _, ok := reopened.find(key, txid, binding); !ok {
			t.Fatal("result expired before the restart window")
		}
		now = loadTime.Add(window)
		if _, ok := reopened.find(key, txid, binding); ok {
			t.Fatal("rollback extended the result beyond its restart window")
		}
		reopened.prune(now)
		if _, err := os.Stat(filepath.Join(reopened.dir, key+".json")); !os.IsNotExist(err) {
			t.Fatalf("expired record remains: %v", err)
		}
	})
}
