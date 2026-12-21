package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBRC105PaidResultPrefixRefusals(t *testing.T) {
	const invalidBody = `{"status":"error","code":"ERR_INVALID_DERIVATION_PREFIX","description":"The BRC-105 derivation prefix is unknown, expired or already used.","error":"The BRC-105 derivation prefix is unknown, expired or already used."}` + "\n"
	const busyBody = `{"status":"error","code":"ERR_PAYMENT_OUTCOME_UNCERTAIN","description":"The payment transaction is already being checked.","error":"The payment transaction is already being checked."}` + "\n"
	const savedBody = `{"ok":true}`
	for _, tc := range []struct {
		name  string
		code  int
		body  string
		retry string
	}{
		{"unknown", 400, invalidBody, ""},
		{"expired", 400, invalidBody, ""},
		{"other identity", 400, invalidBody, ""},
		{"other body", 400, invalidBody, ""},
		{"used and saved", 201, savedBody, ""},
		{"saved during retry with different content type", 400, invalidBody, ""},
		{"used after crash", 400, invalidBody, ""},
		{"in flight", 409, busyBody, "1"},
		{"non-opted-in", 400, invalidBody, ""},
		{"tracking full", 400, invalidBody, ""},
		{"reply window ended", 400, invalidBody, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			prefixes, err := openBRC105PrefixStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = prefixes.close() })
			recovery, err := openBRC105RecoveryStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(recovery.close)
			gate := &brc105Gate{prefixes: prefixes, recovery: recovery}
			store := openPaidResults(dir, slog.Default())
			now := time.Now()
			store.now = func() time.Time { return now }
			payment := brc105PaymentEnvelope{
				DerivationPrefix: "cHJlZml4", DerivationSuffix: "c3VmZml4", Transaction: brc105AtomicPayment(t, 10),
			}
			envelope, err := json.Marshal(payment)
			if err != nil {
				t.Fatal(err)
			}
			request := func(body string) *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(body))
				r.Header.Set(HeaderBSVPayment, string(envelope))
				r.Header.Set("Content-Type", "application/json")
				return r
			}
			original := store.beginPaidResult(request("original"), time.Hour)
			originalResult := original.Context().Value(paidResultKey{}).(*paidResultRequest)
			originalResult.binding.Identity = [32]byte{1}
			defer originalResult.finishInFlight()
			key, txid := paidResultCredential(original, paymentMethodBRC105)
			if key == "" {
				t.Fatal("could not construct a BRC-105 result key")
			}
			if tc.name != "unknown" {
				if err := prefixes.issueBound(payment.DerivationPrefix, "owner", brc105PriceBinding{}); err != nil {
					t.Fatal(err)
				}
				if err := prefixes.claim(payment.DerivationPrefix, "owner", txid); err != nil {
					t.Fatal(err)
				}
				if err := recovery.reserve(); err != nil {
					t.Fatal(err)
				}
				name, err := recovery.save(brc105RecoveryRecord{TxID: txid, BEEF: payment.Transaction, Derivation: "sealed"})
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "tracking full" {
					store.inFlight = make(map[string]*paidResultInFlight)
					for i := range paidResultInFlightMax {
						store.inFlight[fmt.Sprint(i)] = &paidResultInFlight{}
					}
				}
				tx := parseBRC105Transaction(payment.Transaction).Tx
				if err := originalResult.consumeBRC105(gate, name, &payment, txid, tx); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "expired":
				prefixes.now = func() time.Time { return time.Now().Add(brc105PrefixTTL) }
			case "reply window ended":
				now = now.Add(time.Hour)
			case "used and saved", "saved during retry with different content type":
				deadline := now.Add(time.Hour)
				store.save(key, paidResult{TxID: txid, Binding: originalResult.binding, Window: time.Hour,
					Expires: deadline, Status: 201, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(savedBody)}, deadline)
				originalResult.finishInFlight()
			case "used after crash":
				if store.inFlight[key] == nil {
					t.Fatal("the original process was missing its in-flight entry")
				}
				if err := prefixes.close(); err != nil {
					t.Fatal(err)
				}
				prefixes, err = openBRC105PrefixStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				recovery.close()
				recovery, err = openBRC105RecoveryStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(recovery.close)
				gate = &brc105Gate{prefixes: prefixes, recovery: recovery}
				store = openPaidResults(dir, slog.Default())
			}
			body, identity := "original", "owner"
			if tc.name == "other body" {
				body = "changed"
			}
			r := request(body)
			if tc.name == "saved during retry with different content type" {
				r.Header.Set("Content-Type", "text/plain")
			}
			if tc.name != "non-opted-in" {
				r = store.beginPaidResult(r, time.Hour)
				req := r.Context().Value(paidResultKey{}).(*paidResultRequest)
				req.binding.Identity = originalResult.binding.Identity
				if tc.name == "other identity" {
					identity = "other"
					req.binding.Identity = [32]byte{2}
				}
			}
			w := httptest.NewRecorder()
			// These cases already missed their initial lookup while the original
			// was settling or running, and recheck at the used-prefix refusal.
			lateLookup := tc.name == "in flight" || tc.name == "saved during retry with different content type"
			if lateLookup || !replayPaidResult(w, r, nil) {
				pg := &PaymentGate{brc105: gate}
				if _, _, kept := pg.keepBRC105Payment(w, r, payment.DerivationPrefix, identity,
					brc105RecoveryRecord{TxID: txid}, anvilwallet.EarningsDerivation{}); kept {
					t.Fatal("the retry kept a second payment")
				}
			}
			wantHeader := http.Header{"Content-Type": {"application/json"}}
			if tc.retry != "" {
				wantHeader.Set("Retry-After", tc.retry)
			}
			if w.Code != tc.code || w.Body.String() != tc.body || !reflect.DeepEqual(w.Result().Header, wantHeader) {
				t.Fatalf("HTTP %d, headers %v, body %q", w.Code, w.Header(), w.Body.String())
			}
		})
	}
}

func TestStorageBRC105PaidResultReplayWhileHandlerRuns(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		panics     bool
	}{
		{"upload", "/upload", false},
		{"renew", "/renew", false},
		{"upload handler panic", "/upload", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path + "?view=paid"
			f := newPaidStorageFixture(t, paidStorageRate)
			customer := payingClient(t, brc105BuiltValid)
			data := []byte("paid request in progress")
			body := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60}`, len(data))
			if tc.path == "/renew" {
				_, _, url := paidUpload(t, f, customer, data)
				body = fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, url)
			}
			initialCharges := len(f.wallet.internalized())
			base := f.client.Transport
			abort := errors.New("test paid handler panic")
			if tc.panics {
				base = paymentRoundTripFunc(func(r *http.Request) (resp *http.Response, err error) {
					defer func() {
						if failure := recover(); failure != nil {
							if failure != abort {
								panic(failure)
							}
							err = abort
						}
					}()
					return f.client.Transport.RoundTrip(r)
				})
			}
			capture := &brc105CaptureTransport{base: base}
			originalAuth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
			var retryAfter string
			// AuthFetch reconstructs the signed response with only x-bsv headers.
			replayWire := paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := f.client.Transport.RoundTrip(r)
				if err == nil && resp.StatusCode == http.StatusConflict {
					retryAfter = resp.Header.Get("Retry-After")
				}
				return resp, err
			})
			replayAuth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: replayWire}), authhttp.WithoutLogging())
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var runs atomic.Int32
			f.srv.beforeStorageCharge = func() {
				if runs.Add(1) == 1 {
					close(entered)
					<-release
					if tc.panics {
						panic(abort)
					}
				}
			}
			var original storageResultReply
			var originalErr error
			go func() {
				defer close(done)
				original, originalErr = fetchStorageResult(t, originalAuth, path, body, "")
			}()
			released := false
			defer func() {
				if !released {
					close(release)
				}
				<-done
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatalf("original finished before running the handler: HTTP %d, %v", original.status, originalErr)
			case <-time.After(10 * time.Second):
				t.Fatal("original did not reach the paid handler")
			}
			payment := capture.payment()
			if payment == "" {
				t.Fatal("original request carried no payment")
			}
			busy, err := fetchStorageResult(t, replayAuth, path, body, payment)
			var refusal codedError
			if err != nil || busy.status != http.StatusConflict || retryAfter != "1" ||
				json.Unmarshal([]byte(busy.body), &refusal) != nil || refusal.Code != "ERR_PAYMENT_OUTCOME_UNCERTAIN" {
				t.Fatalf("in-flight retry = HTTP %d, Retry-After %q, body %q, error %v", busy.status, retryAfter, busy.body, err)
			}
			if !tc.panics {
				// The decoded query is the same. The signed raw query differs.
				changedQuery := tc.path + "?view=%70aid"
				if tc.path == "/renew" {
					assertStorageResultRefusal(t, replayAuth, changedQuery, body, payment, 503, "ERR_STORAGE_BUSY")
				} else {
					assertStorageResultRefusal(t, replayAuth, changedQuery, body, payment, 400, "ERR_INVALID_DERIVATION_PREFIX")
				}
			}
			close(release)
			released = true
			<-done
			if tc.panics {
				if originalErr == nil || !strings.Contains(originalErr.Error(), abort.Error()) {
					t.Fatalf("expected the paid handler to panic, got %v", originalErr)
				}
				assertStorageResultRefusal(t, replayAuth, path, body, payment, 400, "ERR_INVALID_DERIVATION_PREFIX")
			} else {
				if originalErr != nil || original.status != http.StatusOK {
					t.Fatalf("original = HTTP %d, %v", original.status, originalErr)
				}
				replayed, err := fetchStorageResult(t, replayAuth, path, body, payment)
				assertStorageReplay(t, replayed, original, err)
			}
			if charged := len(f.wallet.internalized()) - initialCharges; runs.Load() != 1 || charged != 1 {
				t.Fatalf("handler runs = %d, charges = %d, want one each", runs.Load(), charged)
			}
		})
	}
}

type paidResultVerifierWallet struct {
	wallet.Interface
	verify func()
}

func (w paidResultVerifierWallet) VerifyAtomicBEEF(context.Context, []byte) (bool, error) {
	w.verify()
	return true, nil
}

func TestStorageBRC105PaidResultSavedAfterFirstLookup(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	const path, body = "/upload", `{"fileSize":32,"retentionPeriod":60}`
	capture := &brc105CaptureTransport{base: f.client.Transport}
	originalAuth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	replayAuth := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())

	verifying, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOriginal := sync.OnceFunc(func() { close(release) })
	var checks, runs atomic.Int32
	gate := f.srv.paymentGate.brc105
	gate.wallet = paidResultVerifierWallet{Interface: gate.wallet, verify: func() {
		switch checks.Add(1) {
		case 1:
			// Hold the original before its prefix is claimed or tracked.
			close(verifying)
			<-release
		case 2:
			// The retry has missed its first lookup. Save the original's
			// result before the retry reaches the used-prefix check.
			releaseOriginal()
			<-done
		}
	}}
	f.srv.beforeStorageCharge = func() { runs.Add(1) }
	var original storageResultReply
	var originalErr error
	go func() {
		defer close(done)
		original, originalErr = fetchStorageResult(t, originalAuth, path, body, "")
	}()
	defer func() {
		releaseOriginal()
		<-done
	}()
	select {
	case <-verifying:
	case <-done:
		t.Fatalf("original finished before proof verification: HTTP %d, %v", original.status, originalErr)
	case <-time.After(10 * time.Second):
		t.Fatal("original did not reach proof verification")
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("original request carried no payment")
	}
	replayed, err := fetchStorageResult(t, replayAuth, path, body, payment)
	if checks.Load() != 2 {
		t.Fatalf("proof checks = %d, want two, retry HTTP %d, error %v", checks.Load(), replayed.status, err)
	}
	<-done
	if originalErr != nil || original.status != http.StatusOK {
		t.Fatalf("original = HTTP %d, %v", original.status, originalErr)
	}
	assertStorageReplay(t, replayed, original, err)
	if charged := len(f.wallet.internalized()); runs.Load() != 1 || charged != 1 {
		t.Fatalf("handler runs = %d, charges = %d, want one each", runs.Load(), charged)
	}
}
