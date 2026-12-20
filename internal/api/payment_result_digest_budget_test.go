package api

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/stretchr/testify/require"
)

func TestStorageResultDigestKeepsRecordAndAggregateBudget(t *testing.T) {
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.PublicURL = "https://storage.invalid/" + strings.Repeat("&", 3924)
	})
	customer := payingClient(t, brc105BuiltValid)
	capture := &captureStorageResult{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	const body = `{"fileSize":4,"retentionPeriod":60}`
	settled, payment := payForStorageResult(t, auth, capture, "/upload", body)
	replayed, err := fetchStorageResult(t, auth, "/upload", body, payment)
	assertStorageReplay(t, replayed, settled, err)
	require.Len(t, f.wallet.internalized(), 1)

	r := httptest.NewRequest(http.MethodPost, "/upload", nil)
	r.Header.Set(HeaderBSVPayment, payment)
	key, _ := paidResultCredential(r, paymentMethodBRC105)
	record, size, err := f.srv.paidResults.read(key + ".json")
	require.NoError(t, err)
	require.NotNil(t, record.Binding.ContentTypeDigest)
	encoded, err := json.Marshal(record)
	require.NoError(t, err)
	require.Greater(t, len(encoded), paidResultMaxRecordBytes)
	legacy := record
	legacy.Binding.ContentTypeDigest = nil
	encoded, err = json.Marshal(legacy)
	require.NoError(t, err)
	require.Equal(t, len(encoded), size)
	require.LessOrEqual(t, size, paidResultMaxRecordBytes)

	dir := t.TempDir()
	store := openPaidResults(dir, f.srv.paidResults.logger)
	require.NotNil(t, store)
	fillPaidResultBudget(t, store, paidResultMaxBytes-size)
	store.save(key, record, record.Expires)
	require.Equal(t, paidResultMaxBytes, store.bytes)
	require.Equal(t, size, store.entries[key].size)

	// A rewrite at capacity charges the same bytes. Restart must index all
	// the records even though their combined on-disk size exceeds the pool.
	entry, err := store.rewriteLocked(key, store.entries[key], record)
	require.NoError(t, err)
	require.Equal(t, size, entry.size)
	require.Equal(t, paidResultMaxBytes, store.bytes)
	reopened := openPaidResults(dir, store.logger)
	require.NotNil(t, reopened)
	require.Equal(t, paidResultMaxBytes, reopened.bytes)
	require.Equal(t, size, reopened.entries[key].size)
	require.Empty(t, reopened.unindexed)
}

func fillPaidResultBudget(t *testing.T, store *paidResultStore, budget int) {
	t.Helper()
	deadline := time.Now().Add(time.Hour)
	filler := paidResult{
		TxID: strings.Repeat("ab", 32), Status: http.StatusOK, Expires: deadline,
		Window: time.Hour, Header: http.Header{"X-Fill": {""}},
	}
	encoded, err := json.Marshal(filler)
	require.NoError(t, err)
	base := len(encoded)
	for i := 0; store.bytes < budget; i++ {
		left := budget - store.bytes
		size := min(left, paidResultMaxRecordBytes)
		if left > size && left-size < base {
			size -= base
		}
		require.GreaterOrEqual(t, size, base)
		filler.Header.Set("X-Fill", strings.Repeat("a", size-base))
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(i))))
		before := store.bytes
		store.save(key, filler, deadline)
		require.Equal(t, before+size, store.bytes)
	}
}
