package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/stretchr/testify/require"
)

const storageReadinessUpload = `{"fileSize":4,"retentionPeriod":60}`

// Capture the HTTP headers before AuthFetch reconstructs the signed response.
type storageReadinessResponses struct {
	base    http.RoundTripper
	refusal http.Header
}

func (c *storageReadinessResponses) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusServiceUnavailable {
		c.refusal = resp.Header.Clone()
	}
	return resp, err
}

func requireStorageRecordingRefusal(t *testing.T, client *authhttp.AuthFetch, wire *storageReadinessResponses, path, body string) {
	t.Helper()
	wire.refusal = nil
	result, err := fetchStorageResult(t, client, path, body, "")
	require.NoError(t, err, path)
	require.Equal(t, http.StatusServiceUnavailable, result.status, "%s: %s", path, result.body)
	require.Contains(t, result.body, "ERR_PAYMENT_RECORDING")
	require.Equal(t, "1", wire.refusal.Get("Retry-After"))
	require.Contains(t, strings.Split(wire.refusal.Get("Access-Control-Expose-Headers"), ", "), "Retry-After")
	require.Empty(t, wire.refusal.Get(headerBRC105Prefix))
	require.Empty(t, wire.refusal.Get(headerBRC105Transports))
}

func TestStorageBRC105OfferRequiresRecoveryCapacity(t *testing.T) {
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.EndpointPrices["/status"] = 10
	})
	t.Run("upload preflight", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/upload", nil)
		req.Header.Set("Origin", "https://app.example")
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "content-type, x-bsv-payment")
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code)
		require.Contains(t, strings.Split(w.Header().Get("Access-Control-Expose-Headers"), ", "), "Retry-After")
	})
	brc105 := f.srv.paymentGate.brc105
	var recoveryFree atomic.Int64
	recoveryFree.Store(100 * storageTestGiB)
	f.store, f.clock = newStorageTestStore(t, func(o *storage.Options) {
		o.PricePerGBMonthSats = paidStorageRate
		o.FreeBytes = func(path string) (int64, error) {
			if path == brc105.recovery.dir {
				return recoveryFree.Load(), nil
			}
			return 100 * storageTestGiB, nil
		}
	})
	f.srv.SetStorage(f.store, f.store.Options())
	customer := payingClient(t, brc105BuiltValid)
	_, _, url := paidUpload(t, f, customer, []byte("renewal target"))
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, url)
	wire := &storageReadinessResponses{base: f.client.Transport}
	client := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: wire}), authhttp.WithoutLogging())

	refuseOffers := func(t *testing.T) {
		t.Helper()
		brc105.prefixes.mu.Lock()
		appends := brc105.prefixes.appends
		brc105.prefixes.mu.Unlock()
		for _, req := range []struct{ path, body string }{{"/upload", storageReadinessUpload}, {"/renew", renew}} {
			requireStorageRecordingRefusal(t, client, wire, req.path, req.body)
		}
		brc105.prefixes.mu.Lock()
		gotAppends := brc105.prefixes.appends
		brc105.prefixes.mu.Unlock()
		require.Equal(t, appends, gotAppends, "a refused offer must not write the prefix journal")
	}

	t.Run("full recovery store", func(t *testing.T) {
		brc105.recovery.mu.Lock()
		count := brc105.recovery.count
		brc105.recovery.count = brc105RecoveryCapacity
		brc105.recovery.mu.Unlock()
		t.Cleanup(func() {
			brc105.recovery.mu.Lock()
			brc105.recovery.count = count
			brc105.recovery.mu.Unlock()
		})
		refuseOffers(t)

		capture := &brc105CaptureTransport{base: f.client.Transport}
		_, _, w := newKeyWallet(t)
		other := authhttp.New(unpayingClient{w}, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
		_, err := other.Fetch(t.Context(), "https://storage.invalid/status", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
		require.Error(t, err)
		require.NotEmpty(t, capture.challenge().Get(headerBRC105Prefix))
		require.Empty(t, capture.challenge().Get(headerBRC105Transports))
	})

	t.Run("free space floor", func(t *testing.T) {
		const reserved = 64 << 10
		_, err := f.store.Reserve(reserved, 60, time.Minute)
		require.NoError(t, err)
		floor := f.store.Options().MinFreeBytes
		recoveryFree.Store(floor + reserved + brc105StorageRecoveryMaxBytes)
		refuseOffers(t)

		recoveryFree.Add(1)
		for _, req := range []struct{ path, body string }{{"/upload", storageReadinessUpload}, {"/renew", renew}} {
			_, offer := stagedMultipartPayment(t, customer, f.client.Transport, req.path, req.body)
			require.NotEmpty(t, offer.Get(headerBRC105Prefix), req.path)
			require.Equal(t, "header, multipart", offer.Get(headerBRC105Transports), req.path)
		}
		require.EqualValues(t, reserved, f.store.Status().Reserved)
	})
}

func TestOrdinaryRouteExposesRetryAfter(t *testing.T) {
	srv := testServerWithConfig(t, func(*ServerConfig) {})
	t.Cleanup(srv.Close)
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	req.Header.Set("Origin", "https://app.example")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, strings.Split(w.Header().Get("Access-Control-Expose-Headers"), ", "), "Retry-After")
}

func TestStorageAndFeedRateLimitsExposeRetryAfter(t *testing.T) {
	for _, route := range []struct {
		method, path string
	}{
		{http.MethodGet, "/cdn/object"},
		{http.MethodPut, "/put"},
		{http.MethodGet, "/f/feed"},
	} {
		t.Run(route.path, func(t *testing.T) {
			srv := testServerWithConfig(t, func(cfg *ServerConfig) {
				cfg.MessageboxRateLimit = 1
				cfg.MessageboxRateBurst = 1
			})
			t.Cleanup(srv.Close)
			request := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(route.method, route.path, nil)
				req.Header.Set("Origin", "https://app.example")
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)
				return w
			}
			require.NotEqual(t, http.StatusTooManyRequests, request().Code)
			w := request()
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
			require.Equal(t, "1", w.Header().Get("Retry-After"))
			require.Contains(t, strings.Split(w.Header().Get("Access-Control-Expose-Headers"), ", "), "Retry-After")
		})
	}
}

func TestStorageBRC105OfferRequiresWritableRecoveryDirectory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		skipRoot bool
		block    func(*testing.T, string)
	}{
		{"mode 0555", true, func(t *testing.T, dir string) {
			info, err := os.Stat(dir)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(dir, 0555))
			t.Cleanup(func() { require.NoError(t, os.Chmod(dir, info.Mode().Perm())) })
		}},
		{"mode 0300", true, func(t *testing.T, dir string) {
			info, err := os.Stat(dir)
			require.NoError(t, err)
			require.NoError(t, os.Chmod(dir, 0300))
			t.Cleanup(func() { require.NoError(t, os.Chmod(dir, info.Mode().Perm())) })
		}},
		{"regular file", false, func(t *testing.T, dir string) {
			require.NoError(t, os.Rename(dir, dir+".saved"))
			t.Cleanup(func() { require.NoError(t, os.Rename(dir+".saved", dir)) })
			require.NoError(t, os.WriteFile(dir, nil, 0600))
			t.Cleanup(func() { require.NoError(t, os.Remove(dir)) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipRoot && os.Geteuid() == 0 {
				t.Skip("root bypasses directory permission bits")
			}
			f := newPaidStorageFixture(t, paidStorageRate)
			brc105 := f.srv.paymentGate.brc105
			_, customerHex, customer := newKeyWallet(t)
			data := []byte("renewal target")
			obj := putStorageFile(t, f.store, customerHex, "text/plain", data, 60)
			_, err := f.store.AdvertiseObject(t.Context(), f.srv.storageInstalled().advertiser, obj.ID)
			require.NoError(t, err)
			renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))
			requests := []struct{ path, body string }{{"/upload", storageReadinessUpload}, {"/renew", renew}}
			wire := &storageReadinessResponses{base: f.client.Transport}
			client := authhttp.New(unpayingClient{customer}, authhttp.WithHttpClient(&http.Client{Transport: wire}), authhttp.WithoutLogging())

			if !t.Run("refuse while blocked", func(t *testing.T) {
				tc.block(t, brc105.recovery.dir)
				for range 2 {
					for _, req := range requests {
						requireStorageRecordingRefusal(t, client, wire, req.path, req.body)
					}
				}
				brc105.prefixes.mu.Lock()
				appends := brc105.prefixes.appends
				brc105.prefixes.mu.Unlock()
				require.Zero(t, appends, "refused offers must leave the prefix journal untouched")
			}) {
				return
			}

			for _, req := range requests {
				capture := &brc105CaptureTransport{base: f.client.Transport}
				client := authhttp.New(unpayingClient{customer}, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
				_, err := fetchStorageResult(t, client, req.path, req.body, "")
				require.Error(t, err, "the client declines the payable offer")
				require.NotEmpty(t, capture.challenge().Get(headerBRC105Prefix), req.path)
				require.Equal(t, "header, multipart", capture.challenge().Get(headerBRC105Transports), req.path)
			}
		})
	}
}

func TestStorageBRC105RecoveryWriteFailureIsRetryable(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	_, _, url := paidUpload(t, f, customer, []byte("renewal target"))
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, url)
	wire := &storageReadinessResponses{base: f.client.Transport}
	f.client.Transport = wire
	client := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())

	for _, req := range []struct{ path, body string }{{"/upload", storageReadinessUpload}, {"/renew", renew}} {
		t.Run(req.path, func(t *testing.T) {
			payment, _ := stagedMultipartPayment(t, customer, f.client.Transport, req.path, req.body)
			dir := f.srv.paymentGate.brc105.recovery.dir
			// A file in place of the directory fails the recovery write even
			// when the test process can ignore directory permission bits.
			require.NoError(t, os.Rename(dir, dir+".saved"))
			t.Cleanup(func() { require.NoError(t, os.Rename(dir+".saved", dir)) })
			require.NoError(t, os.WriteFile(dir, nil, 0600))
			t.Cleanup(func() { require.NoError(t, os.Remove(dir)) })
			insertions := len(f.wallet.internalized())
			wire.refusal = nil

			var result storageResultReply
			var err error
			if req.path == "/upload" {
				result, err = fetchStorageResult(t, client, req.path, req.body, payment)
			} else {
				result, err = sendStorageMultipart(t, f, customer, req.path, payment, req.body)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, result.status, result.body)
			require.Contains(t, result.body, "ERR_PAYMENT_RECORDING")
			require.Equal(t, "1", wire.refusal.Get("Retry-After"))
			require.Len(t, f.wallet.internalized(), insertions)
		})
	}
}
