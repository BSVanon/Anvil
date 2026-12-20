package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func payForStorageResult(t *testing.T, auth *authhttp.AuthFetch, capture *captureStorageResult, path, body string) (storageResultReply, string) {
	t.Helper()
	capture.payment = ""
	reply, err := fetchStorageResult(t, auth, path, body, "")
	if err != nil || reply.status != http.StatusOK || capture.payment == "" {
		t.Fatalf("paid %s = %d (%v)", path, reply.status, err)
	}
	return reply, capture.payment
}

func resultUploadLink(t *testing.T, reply storageResultReply) (string, string) {
	t.Helper()
	var grant struct{ UploadURL string }
	if json.Unmarshal([]byte(reply.body), &grant) != nil || grant.UploadURL == "" {
		t.Fatal("missing upload authorization")
	}
	link, err := url.Parse(grant.UploadURL)
	if err != nil || link.Query().Get("objectID") == "" {
		t.Fatal("invalid upload authorization")
	}
	return grant.UploadURL, link.Query().Get("objectID")
}

func TestStoragePaidReplayAfterPriceOrLimitsChange(t *testing.T) {
	for _, change := range []string{"zero price", "lower limits"} {
		t.Run(change, func(t *testing.T) {
			var cfg ServerConfig
			f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
			customer := payingClient(t, brc105BuiltValid)
			key, err := customer.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			if err != nil {
				t.Fatal(err)
			}
			id := key.PublicKey.ToDERHex()
			f.srv.SetStorageAccess(config.AllowListed, []string{id})
			capture := &captureStorageResult{base: f.client.Transport}
			auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())

			data := []byte("paid file before configuration change")
			hash := sha256.Sum256(data)
			upload := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":120,"sha256":"%x"}`, len(data), hash)
			first, _ := payForStorageResult(t, auth, capture, "/upload", upload)
			firstLink, objectID := resultUploadLink(t, first)
			if put := storageDirectPut(t, f, firstLink, data); put.Code != http.StatusOK {
				t.Fatalf("initial PUT = %d %s", put.Code, put.Body.String())
			}
			renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":120}`, storageTestURL(t, data))
			renewResult, renewPayment := payForStorageResult(t, auth, capture, "/renew", renew)
			upResult, upPayment := payForStorageResult(t, auth, capture, "/upload", upload)
			before, ok, err := f.store.Get(objectID)
			if err != nil || !ok {
				t.Fatal("original object missing")
			}

			opts := f.store.Options()
			if change == "zero price" {
				opts.PricePerGBMonthSats = 0
				cfg.EndpointPrices = nil
			} else {
				opts.MaxRetentionMinutes = 60
				opts.MaxObjectBytes = int64(len(data) - 1)
			}
			restartStorageResultsWithOptions(t, f, cfg, opts, config.AllowListed, id)
			if change == "zero price" && f.srv.paymentGate != nil {
				t.Fatal("free storage fixture still has a payment gate")
			}
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			got, err := fetchStorageResult(t, auth, "/renew", renew, renewPayment)
			assertStorageReplay(t, got, renewResult, err)
			got, err = fetchStorageResult(t, auth, "/upload", upload, upPayment)
			assertStorageReplay(t, got, upResult, err)
			if change == "zero price" {
				mp, err := sendStorageMultipart(t, f, customer, "/upload", upPayment, upload)
				assertStorageReplay(t, mp, upResult, err)
				mp, err = sendStorageMultipart(t, f, customer, "/renew", renewPayment, renew)
				assertStorageReplay(t, mp, renewResult, err)
				for _, request := range []struct{ path, body, payment string }{
					{"/upload", upload, upPayment},
					{"/renew", renew, renewPayment},
				} {
					mp, err := sendStorageMultipartType(t, f, customer, request.path, request.payment, request.body, "text/plain")
					require.NoError(t, err)
					require.Equal(t, http.StatusBadRequest, mp.status, mp.body)
					require.Contains(t, mp.body, "ERR_MALFORMED_PAYMENT")
					resp, err := auth.Fetch(t.Context(), "https://storage.invalid"+request.path, &authhttp.SimplifiedFetchRequestOptions{
						Method: http.MethodPost, Body: []byte(request.body),
						Headers: map[string]string{"Content-Type": "text/plain", HeaderBSVPayment: request.payment},
					})
					require.NoError(t, err)
					header, err := readStorageResult(resp)
					require.NoError(t, err)
					require.Equal(t, http.StatusBadRequest, header.status, header.body)
					require.Contains(t, header.body, "ERR_MALFORMED_PAYMENT")
				}
			}
			upLink, upID := resultUploadLink(t, got)
			if res, ok := f.store.Reservation(upID); !ok || res.Size != int64(len(data)) ||
				res.ExpectedHash != hex.EncodeToString(hash[:]) || f.store.Status().Reserved != int64(len(data)) {
				t.Fatal("original paid reservation missing after restart")
			}
			after, ok, err := f.store.Get(objectID)
			if err != nil || !ok || after.Expiry != before.Expiry || len(f.wallet.internalized()) != 3 ||
				f.wallet.createCalls.Load() != 2 {
				t.Fatal("replay extended the object or settled twice")
			}

			if err := f.store.BlockHash(hex.EncodeToString(hash[:])); err != nil {
				t.Fatal(err)
			}
			assertStorageResultRefusal(t, auth, "/upload", upload, upPayment, 403, "ERR_HASH_BLOCKED")
			assertStorageResultRefusal(t, auth, "/renew", renew, renewPayment, 403, "ERR_HASH_BLOCKED")
			if change == "zero price" {
				for path, body := range map[string]string{"/upload": upload, "/renew": renew} {
					payment := upPayment
					if path == "/renew" {
						payment = renewPayment
					}
					reply, err := sendStorageMultipart(t, f, customer, path, payment, body)
					require.NoError(t, err)
					require.Equal(t, http.StatusForbidden, reply.status)
					require.Contains(t, reply.body, "ERR_HASH_BLOCKED")
				}
			}
			if err := f.store.UnblockHash(hex.EncodeToString(hash[:])); err != nil {
				t.Fatal(err)
			}
			f.srv.SetStorageAccess(config.AllowListed, nil)
			assertStorageResultRefusal(t, auth, "/upload", upload, upPayment, 403, "ERR_STORAGE_NOT_ALLOWED")
			assertStorageResultRefusal(t, auth, "/renew", renew, renewPayment, 403, "ERR_STORAGE_NOT_ALLOWED")
			if change == "zero price" {
				mp, err := sendStorageMultipart(t, f, customer, "/upload", upPayment, upload)
				require.NoError(t, err)
				require.Equal(t, http.StatusForbidden, mp.status)
				require.Contains(t, mp.body, "ERR_STORAGE_NOT_ALLOWED")
			}
			if change == "lower limits" {
				// New requests retain the limit-before-admission refusal order.
				assertStorageResultRefusal(t, auth, "/upload", upload, "", 400, "ERR_INVALID_SIZE")
				assertStorageResultRefusal(t, auth, "/renew", renew, "", 400, "ERR_INVALID_TIME")
			}
			if put := storageDirectPut(t, f, upLink, data); put.Code != http.StatusOK {
				t.Fatalf("restored PUT = %d %s", put.Code, put.Body.String())
			}
		})
	}
}

func TestStoragePaidRetirementSurvivesRestart(t *testing.T) {
	for _, finish := range []string{"blocked then unblocked", "rewrite failure then deletion", "expired then clock rollback"} {
		t.Run(finish, func(t *testing.T) {
			var cfg ServerConfig
			f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
			customer := payingClient(t, brc105BuiltValid)
			capture := &captureStorageResult{base: f.client.Transport}
			auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
			data := []byte("terminal paid upload")
			hash := fmt.Sprintf("%x", sha256.Sum256(data))
			body := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60,"sha256":%q}`, len(data), hash)
			first, payment := payForStorageResult(t, auth, capture, "/upload", body)
			link, id := resultUploadLink(t, first)
			switch finish {
			case "blocked then unblocked":
				if err := f.store.BlockHash(hash); err != nil {
					t.Fatal(err)
				}
				if put := storageDirectPut(t, f, link, data); put.Code != http.StatusForbidden || codeOf(t, put) != "ERR_HASH_BLOCKED" {
					t.Fatalf("blocked PUT = %d %s", put.Code, put.Body.String())
				}
				if err := f.store.UnblockHash(hash); err != nil {
					t.Fatal(err)
				}
			case "rewrite failure then deletion":
				results := f.srv.paidResults
				rewriteAttempted := false
				results.mu.Lock()
				results.writeRecord = func(string, []byte) (bool, error) {
					rewriteAttempted = true
					return false, errors.New("injected result rewrite failure")
				}
				results.mu.Unlock()
				if put := storageDirectPut(t, f, link, data); put.Code != http.StatusOK || !rewriteAttempted {
					t.Fatalf("successful PUT with failed rewrite = %d %s", put.Code, put.Body.String())
				}
				if err := f.store.Delete(id); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := f.store.Get(id); err != nil || ok {
					t.Fatal("committed object survived deletion")
				}
			case "expired then clock rollback":
				f.clock.Advance(time.Hour)
				if put := storageDirectPut(t, f, link, data); put.Code != http.StatusGone || codeOf(t, put) != "ERR_UPLOAD_EXPIRED" {
					t.Fatalf("expired PUT = %d %s", put.Code, put.Body.String())
				}
				f.clock.Advance(-time.Hour)
			}

			restartStorageResultsFixture(t, f, cfg, config.AllowOpen)
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			got, err := fetchStorageResult(t, auth, "/upload", body, payment)
			assertStorageReplay(t, got, first, err)
			if put := storageDirectPut(t, f, link, data); put.Code != http.StatusGone || codeOf(t, put) != "ERR_UPLOAD_EXPIRED" {
				t.Fatalf("retired PUT = %d %s", put.Code, put.Body.String())
			}
			if f.store.Status().Reserved != 0 || len(f.wallet.internalized()) != 1 {
				t.Fatal("replay restored a retired hold or settled another payment")
			}
		})
	}
}

func TestStoragePaidResultPruneWithoutPaymentGate(t *testing.T) {
	var cfg ServerConfig
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
	customer := payingClient(t, brc105BuiltValid)
	capture := &captureStorageResult{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	_, payment := payForStorageResult(t, auth, capture, "/upload", `{"fileSize":20,"retentionPeriod":60}`)
	request, err := http.NewRequest(http.MethodPost, "/upload", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(HeaderBSVPayment, payment)
	key, _ := paidResultCredential(request, paymentMethodBRC105)

	// Simulate a record whose wall-clock deadline passed before startup,
	// while the other grant remains live for the maintenance tick.
	results := f.srv.paidResults
	expiredKey := strings.Repeat("ef", 32)
	results.save(expiredKey, paidResult{
		TxID: expiredKey, Window: time.Hour, Expires: time.Now().Add(-time.Minute), Status: http.StatusOK,
	}, time.Now().Add(time.Hour))

	opts := f.store.Options()
	opts.PricePerGBMonthSats = 0
	cfg.EndpointPrices = nil
	restartStorageResultsWithOptions(t, f, cfg, opts, config.AllowOpen)
	results = f.srv.paidResults
	if f.srv.paymentGate != nil || results.done == nil {
		t.Fatal("paid result maintenance did not start independently of settlement")
	}
	if _, err := os.Stat(filepath.Join(results.dir, expiredKey+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired record survived startup: %v", err)
	}
	results.mu.Lock()
	entry, ok := results.entries[key]
	results.mu.Unlock()
	if !ok || f.store.Status().Reserved != 20 {
		t.Fatal("live upload credential or reservation was lost")
	}
	ticks := make(chan time.Time, 1)
	ticks <- entry.expires
	close(ticks)
	results.maintain(context.Background(), ticks)
	if _, err := os.Stat(filepath.Join(results.dir, key+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upload credential survived its maintenance tick: %v", err)
	}
	f.clock.Advance(time.Hour)
	f.store.ExpireReservations()
	if f.store.Status().Reserved != 0 {
		t.Fatal("expired upload reservation was retained")
	}
}
