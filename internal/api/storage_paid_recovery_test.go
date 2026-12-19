package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

func storageResultFileKey(payment string) string {
	r := &http.Request{Header: make(http.Header)}
	r.Header.Set(HeaderBSVPayment, payment)
	key, _ := paidResultCredential(r, paymentMethodBRC105)
	return key
}

func TestPaidUploadReplayCapPersistsAcrossRestarts(t *testing.T) {
	for _, retireBeforeCap := range []bool{false, true} {
		name := "pending at first restart"
		if retireBeforeCap {
			name = "retired at first restart"
		}
		t.Run(name, func(t *testing.T) {
			var cfg ServerConfig
			f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
			customer := payingClient(t, brc105BuiltValid)
			capture := &captureStorageResult{base: f.client.Transport}
			auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
			const body = `{"fileSize":10,"retentionPeriod":60}`
			original, payment := payForStorageResult(t, auth, capture, "/upload", body)
			key := storageResultFileKey(payment)
			link, _ := resultUploadLink(t, original)
			put := func() {
				t.Helper()
				if w := storageDirectPut(t, f, link, []byte("0123456789")); w.Code != http.StatusOK {
					t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
				}
			}
			if retireBeforeCap {
				put()
			}
			opts := f.store.Options()
			opts.UploadWindowMinutes = 1
			restartStorageResultsWithOptions(t, f, cfg, opts, config.AllowOpen)
			results := f.srv.paidResults
			shortened, _, err := results.read(key + ".json")
			if err != nil || shortened.Window != time.Minute || shortened.Expires.After(results.loadedAt.Add(time.Minute)) {
				t.Fatalf("first restart did not persist the cap: window=%s expires=%s err=%v", shortened.Window, shortened.Expires, err)
			}
			if !retireBeforeCap {
				if shortened.Reservation == nil || shortened.Reservation.Expires.After(f.clock.Now().Add(time.Minute)) {
					t.Fatal("first restart did not persist the hold deadline")
				}
				put()
			}

			restartStorageResultsWithOptions(t, f, cfg, opts, config.AllowOpen)
			results = f.srv.paidResults
			retired, _, err := results.read(key + ".json")
			if err != nil || retired.Reservation != nil || retired.RetiredUploadID == "" ||
				retired.Window != time.Minute || retired.Expires.After(shortened.Expires) {
				t.Fatalf("second restart extended the deadline or lost retirement: window=%s expires=%s err=%v", retired.Window, retired.Expires, err)
			}
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			got, err := fetchStorageResult(t, auth, "/upload", body, payment)
			assertStorageReplay(t, got, original, err)
			// Stay inside the second process's one-minute window while
			// crossing the persisted deadline of the first process.
			results.mu.Lock()
			results.now = func() time.Time { return shortened.Expires }
			results.mu.Unlock()
			got, err = fetchStorageResult(t, auth, "/upload", body, payment)
			if err != nil || got.status == http.StatusOK {
				t.Fatalf("expired result replay = %d (%v)", got.status, err)
			}
		})
	}
}

func TestPaidUploadIsolatesAndReindexesBadRecord(t *testing.T) {
	for _, fault := range []string{"permissions", "malformed JSON", "missing reservation ID", "missing reply expiry"} {
		t.Run(fault, func(t *testing.T) {
			var cfg ServerConfig
			f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
			customer := payingClient(t, brc105BuiltValid)
			capture := &captureStorageResult{base: f.client.Transport}
			auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
			const goodBody = `{"fileSize":10,"retentionPeriod":60}`
			const badBody = `{"fileSize":11,"retentionPeriod":60}`
			good, goodPayment := payForStorageResult(t, auth, capture, "/upload", goodBody)
			bad, badPayment := payForStorageResult(t, auth, capture, "/upload", badBody)
			link, id := resultUploadLink(t, bad)
			results := f.srv.paidResults
			results.mu.Lock()
			results.writeRecord = func(string, []byte) (bool, error) { return false, errors.New("injected rewrite failure") }
			results.mu.Unlock()
			if w := storageDirectPut(t, f, link, []byte("01234567890")); w.Code != http.StatusOK {
				t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
			}
			if err := f.store.Delete(id); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(results.dir, storageResultFileKey(badPayment)+".json")
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "permissions":
				if err := os.Chmod(file, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadFile(file); !errors.Is(err, os.ErrPermission) {
					t.Skip("test user can read a file with mode 0000")
				}
			case "malformed JSON":
				if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "missing reservation ID", "missing reply expiry":
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				if fault == "missing reservation ID" {
					var hold map[string]json.RawMessage
					if err := json.Unmarshal(fields["Reservation"], &hold); err != nil {
						t.Fatal(err)
					}
					delete(hold, "ID")
					fields["Reservation"], err = json.Marshal(hold)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					delete(fields, "Expires")
				}
				invalid, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, invalid, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			opts := f.store.Options()
			opts.PricePerGBMonthSats = 0
			cfg.EndpointPrices = nil
			restartStorageResultsWithOptions(t, f, cfg, opts, config.AllowOpen)
			results = f.srv.paidResults
			if results == nil || results.done == nil || f.srv.paymentGate != nil {
				t.Fatal("bad record disabled gate-independent paid result maintenance")
			}
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			got, err := fetchStorageResult(t, auth, "/upload", goodBody, goodPayment)
			assertStorageReplay(t, got, good, err)
			if f.store.Status().Reserved != 10 {
				t.Fatal("healthy hold was lost")
			}
			now := time.Now()
			expiringKey := strings.Repeat("ef", 32)
			results.save(expiringKey, paidResult{
				TxID: expiringKey, Window: time.Second, Expires: now.Add(time.Second), Status: http.StatusOK,
			}, now.Add(time.Second))
			ticks := make(chan time.Time, 1)
			tick := func(now time.Time) {
				t.Helper()
				ticks <- now
				close(ticks)
				results.maintain(context.Background(), ticks)
				ticks = make(chan time.Time, 1)
			}
			tick(now.Add(time.Second))
			if _, err := os.Stat(file); err != nil {
				t.Fatalf("invalid record was removed before repair: %v", err)
			}
			if _, err := os.Stat(filepath.Join(results.dir, expiringKey+".json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("maintenance failed to remove an expired record with the index incomplete: %v", err)
			}
			if err := os.Chmod(file, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			tick(now.Add(2 * time.Second))
			retired, _, err := results.read(storageResultFileKey(badPayment) + ".json")
			if err != nil || retired.Reservation != nil || retired.RetiredUploadID != id {
				t.Fatalf("repair lost the retirement marker: %v", err)
			}
			got, err = fetchStorageResult(t, auth, "/upload", badBody, badPayment)
			assertStorageReplay(t, got, bad, err)
			if f.store.Status().Reserved != 10 {
				t.Fatal("reindexing revived a retired hold")
			}
			if w := storageDirectPut(t, f, link, []byte("01234567890")); w.Code != http.StatusGone {
				t.Fatalf("retired link = %d %s", w.Code, w.Body.String())
			}
			f.srv.Close()
			if count := strings.Count(logs.String(), "Paid result could not be indexed"); count != 1 {
				t.Fatalf("bad-record warnings = %d, want 1", count)
			}
		})
	}
}
