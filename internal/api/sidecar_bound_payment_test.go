package api

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestSidecarBoundChallengeOnlyOffersBRC105(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) {
		dynamicPricing(100)(e)
		e.MaxConcurrent = 1
	}, quoting("50"))
	fix := newBRC121Fix(t, 7)
	require.NoError(t, f.srv.paymentGate.startBRC121(fix.wallet, fix.validator, t.TempDir(), slog.Default()))
	f.srv.paymentGate.SetChannelPayments(newChannelPaidFixture(t).service, func(*http.Request) string { return channelTermsPath })

	client := payingClient(t, brc105BuiltValid)
	status, _, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	offer := capture.offer.Header
	require.Equal(t, "1.0", offer.Get(headerBRC105Version))
	require.Equal(t, "50", offer.Get(headerBRC105Sats))
	require.NotEmpty(t, offer.Get(headerBRC105Prefix))
	for _, name := range []string{headerBRC121Sats, headerBRC121Server, headerChannelAccept, headerChannelTerms} {
		require.Empty(t, offer.Get(name), name)
	}
	require.NotContains(t, string(capture.offerBytes), "payee_locking_script_hex")
	require.NotContains(t, string(capture.offerBytes), "accepts")
	require.Equal(t, []uint64{50}, f.wallet.internalized())
}

func TestSidecarBoundChallengeWithoutPrefixIsUnavailable(t *testing.T) {
	for _, cause := range []string{"identity cap", "full store", "issue limiter"} {
		t.Run(cause, func(t *testing.T) {
			f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
			_, _, wallet := newKeyWallet(t)
			client := unpayingClient{wallet}
			pg := f.srv.paymentGate
			prefixes := pg.brc105.prefixes
			switch cause {
			case "identity cap":
				key, err := wallet.GetPublicKey(t.Context(), sdkwallet.GetPublicKeyArgs{IdentityKey: true}, "")
				require.NoError(t, err)
				tag, err := pg.brc105IdentityTag(t.Context(), key.PublicKey)
				require.NoError(t, err)
				for i := range brc105PrefixPerIdentity {
					require.NoError(t, prefixes.issue(fmt.Sprintf("prefix-%d", i), tag))
				}
			case "full store":
				prefixes.mu.Lock()
				for i := range brc105PrefixCapacity {
					prefixes.entries[fmt.Sprintf("prefix-%d", i)] = brc105PrefixEntry{
						expires: time.Now().Add(brc105PrefixTTL), identity: "other",
					}
				}
				prefixes.mu.Unlock()
			case "issue limiter":
				// A one-token limiter without refill. The first quote takes its token.
				pg.issueLimiter = &RateLimiter{burst: 1, buckets: make(map[rateLimiterKey]*bucket)}
				_, _, first, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
				require.Error(t, err)
				require.NotNil(t, first.offer)
				require.NotEmpty(t, first.offer.Header.Get(headerBRC105Prefix))
			}
			status, body, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status)
			require.Contains(t, body, codeSidecarPaymentUnavailable)
			require.Nil(t, capture.offer)
			require.Empty(t, f.wallet.internalized())
		})
	}
}

// captureUnsubmittedSidecarPayment lets the stock client build the paid
// retry and stops its transport before that request reaches the node.
func captureUnsubmittedSidecarPayment(t *testing.T, f *paidSidecarFixture, client *brc105BuildingWallet, method, path string, headers map[string]string, body []byte) string {
	t.Helper()
	blocked := errors.New("payment held by test")
	var payment string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if payment = r.Header.Get(HeaderBSVPayment); payment != "" {
			return nil, blocked
		}
		return f.client.Transport.RoundTrip(r)
	})
	fetcher := authhttp.New(client, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
	_, err := fetcher.Fetch(t.Context(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: method, Headers: headers, Body: body,
	})
	require.ErrorIs(t, err, blocked)
	require.NotEmpty(t, payment)
	return payment
}

func TestSidecarBoundPriceRejectsRequestChangesBeforeConsumingPayment(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("1"))
	client := payingClient(t, brc105BuiltValid)
	const path = "/svc/x/a?q=1"
	small := []byte("a")
	payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodPost, path,
		map[string]string{"Content-Type": "text/plain"}, small)
	for _, tc := range []struct {
		name, method, path, contentType string
		body                            []byte
	}{
		{"body", http.MethodPost, path, "text/plain", bytes.Repeat(small, 900)},
		{"content type", http.MethodPost, path, "application/octet-stream", small},
		{"method", http.MethodGet, path, "text/plain", small},
		{"escaped path", http.MethodPost, "/svc/x/b?q=1", "text/plain", small},
		{"query", http.MethodPost, "/svc/x/a?q=2", "text/plain", small},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, capture, err := f.fetch(t, client, tc.method, tc.path,
				map[string]string{HeaderBSVPayment: payment, "Content-Type": tc.contentType}, tc.body)
			require.Error(t, err)
			require.NotNil(t, capture.offer)
			require.Equal(t, http.StatusPaymentRequired, capture.offer.StatusCode)
			require.Contains(t, string(capture.offerBytes), "does not match a price this node bound")
			require.Len(t, f.stub.recorded(), 1)
			require.Empty(t, f.wallet.internalized())
		})
	}
	status, _, _, err := f.fetch(t, client, http.MethodPost, path,
		map[string]string{HeaderBSVPayment: payment, "Content-Type": "text/plain"}, small)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	calls := f.stub.recorded()
	require.Len(t, calls, 2)
	require.Equal(t, small, calls[0].body)
	require.Equal(t, small, calls[1].body)
	require.Equal(t, []uint64{1}, f.wallet.internalized())
}

func TestSidecarBoundPriceRejectsChangedRegistryEntry(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	client := payingClient(t, brc105BuiltValid)
	const path = "/svc/x/a"
	payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodGet, path, nil, nil)
	entry, ok := f.srv.sidecars.Get("x")
	require.True(t, ok)
	entry.Description = "Updated"
	require.NoError(t, f.srv.sidecars.Set(entry))
	_, _, capture, err := f.fetch(t, client, http.MethodGet, path, map[string]string{HeaderBSVPayment: payment}, nil)
	require.Error(t, err)
	require.NotNil(t, capture.offer)
	require.Contains(t, string(capture.offerBytes), "does not match a price this node bound")
	require.Len(t, f.stub.recorded(), 1)
	require.Empty(t, f.wallet.internalized())
}

func TestSidecarBoundPriceRejectsReplacementUpstream(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	client := payingClient(t, brc105BuiltValid)
	const path = "/svc/x/a"
	payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodGet, path, nil, nil)
	old, ok := f.srv.sidecars.Get("x")
	require.True(t, ok)
	stub := newSidecarStub(t, quoting("80"))
	registry, _ := runSidecarRegistry(t, stub.server.URL, dynamicPricing(100))
	entry, ok := registry.Get("x")
	require.True(t, ok)
	require.NotEqual(t, old.Revision(), entry.Revision())
	f.srv.SetSidecars(registry)
	_, _, capture, err := f.fetch(t, client, http.MethodGet, path, map[string]string{HeaderBSVPayment: payment}, nil)
	require.Error(t, err)
	require.NotNil(t, capture.offer)
	require.Contains(t, string(capture.offerBytes), "does not match a price this node bound")
	require.Len(t, f.stub.recorded(), 1)
	require.Empty(t, stub.recorded())
	require.Empty(t, f.wallet.internalized())
}

func TestSidecarBoundPriceAcrossRegistryRestart(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("offline edit=%t", edited), func(t *testing.T) {
			f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
			client := payingClient(t, brc105BuiltValid)
			const path = "/svc/x/a"
			payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodGet, path, nil, nil)
			if edited {
				file := filepath.Join(f.registryDir, "sidecars.json")
				raw, err := os.ReadFile(file)
				require.NoError(t, err)
				raw = bytes.Replace(raw, []byte(`"max_price_sats": 100`), []byte(`"max_price_sats": 90`), 1)
				require.NoError(t, os.WriteFile(file, raw, 0600))
			}
			registry := sidecar.New(f.registryDir, nil)
			require.NoError(t, registry.Load())
			startSidecarRegistry(t, registry)
			f.srv.SetSidecars(registry)

			status, body, capture, err := f.fetch(t, client, http.MethodGet, path,
				map[string]string{HeaderBSVPayment: payment}, nil)
			if edited {
				require.Error(t, err)
				require.NotNil(t, capture.offer)
				require.Contains(t, string(capture.offerBytes), "does not match a price this node bound")
				require.Empty(t, f.wallet.internalized())
				require.Len(t, f.stub.recorded(), 1)
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, body)
			require.Equal(t, []uint64{50}, f.wallet.internalized())
			require.Len(t, f.stub.recorded(), 2)
		})
	}
}

func TestSidecarBoundPrefixCannotPayStorage(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(500), quoting("410"))
	client := payingClient(t, brc105BuiltValid)
	const svc = "/svc/x/a"
	body := []byte(`{"fileSize":4096,"retentionPeriod":43200}`)
	payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodPost, svc,
		map[string]string{"Content-Type": "application/json"}, body)
	status, response, _, err := f.fetch(t, client, http.MethodPost, "/upload",
		map[string]string{HeaderBSVPayment: payment, "Content-Type": "application/json"}, body)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, response, "ERR_INVALID_DERIVATION_PREFIX")
	require.Empty(t, f.wallet.internalized())
	require.Len(t, f.stub.recorded(), 1)

	// An unbound prefix is accepted by the same storage handler at the same price.
	status, response, _, err = f.fetch(t, client, http.MethodPost, "/upload",
		map[string]string{"Content-Type": "application/json"}, body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, response)
	require.Equal(t, []uint64{410}, f.wallet.internalized())

	// The wrong route did not consume the original prefix.
	status, response, _, err = f.fetch(t, client, http.MethodPost, svc,
		map[string]string{HeaderBSVPayment: payment, "Content-Type": "application/json"}, body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, response)
	require.Equal(t, []uint64{410, 410}, f.wallet.internalized())
}
