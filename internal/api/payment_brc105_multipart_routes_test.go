package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

func TestBRC105MultipartReplaysLegacyStorageResult(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	capture := &captureStorageResult{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	const upload = `{"fileSize":42,"retentionPeriod":60}`
	settled, payment := payForStorageResult(t, auth, capture, "/upload", upload)
	r := httptest.NewRequest(http.MethodPost, "/upload", nil)
	r.Header.Set(HeaderBSVPayment, payment)
	key, _ := paidResultCredential(r, paymentMethodBRC105)
	require.NotEmpty(t, key)
	name := filepath.Join(f.srv.paidResults.dir, key+".json")
	raw, err := os.ReadFile(name)
	require.NoError(t, err)
	var record paidResult
	require.NoError(t, json.Unmarshal(raw, &record))
	require.NotNil(t, record.Binding.ContentTypeDigest)
	require.Equal(t, sha256.Sum256([]byte("application/json")), *record.Binding.ContentTypeDigest)
	record.Binding.ContentTypeDigest = nil
	raw, err = json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(name, raw, 0600))

	replayed, err := sendStorageMultipartType(t, f, customer, "/upload", payment, upload, "text/plain")
	assertStorageReplay(t, replayed, settled, err)
	require.Len(t, f.wallet.internalized(), 1)
}

type sdk411StorageFixture struct {
	Payment string
	Vectors []struct{ Path, Body, ContentType, Wire string }
}

func readSDK411StorageFixture(t *testing.T) sdk411StorageFixture {
	t.Helper()
	var fixture sdk411StorageFixture
	raw, err := os.ReadFile("testdata/brc105-multipart-storage.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Len(t, fixture.Vectors, 2)
	return fixture
}

func TestSDK411StorageMultipartMatchesHeader(t *testing.T) {
	fixture := readSDK411StorageFixture(t)

	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	header := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	data := []byte("SDK multipart storage fixture")
	for i, vector := range fixture.Vectors {
		t.Run(vector.Path, func(t *testing.T) {
			payment, offer := stagedMultipartPayment(t, customer, f.client.Transport, vector.Path, vector.Body)
			require.Equal(t, "header, multipart", offer.Get(headerBRC105Transports))
			require.Contains(t, offer.Get("Access-Control-Expose-Headers"), headerBRC105Transports)
			client := multipartTestClient(customer, f.client.Transport, vector.ContentType)
			send := func() storageResultReply {
				t.Helper()
				resp, err := client.Fetch(t.Context(), "https://storage.invalid"+vector.Path, &authhttp.SimplifiedFetchRequestOptions{
					Method: http.MethodPost, Headers: map[string]string{"Content-Type": vector.ContentType},
					Body: []byte(strings.Replace(vector.Wire, fixture.Payment, payment, 1)),
				})
				require.NoError(t, err)
				result, err := readStorageResult(resp)
				require.NoError(t, err)
				return result
			}
			settled := send()
			require.Equal(t, http.StatusOK, settled.status, settled.body)
			assertStorageReplay(t, send(), settled, nil)
			replayed, err := fetchStorageResult(t, header, vector.Path, vector.Body, payment)
			assertStorageReplay(t, replayed, settled, err)
			require.Len(t, f.wallet.internalized(), i+1)
			if vector.Path == "/upload" {
				link, _ := resultUploadLink(t, settled)
				put := storageDirectPut(t, f, link, data)
				require.Equal(t, http.StatusOK, put.Code, put.Body.String())
			}
		})
	}
}

func TestSDK411StorageMultipartAtPaymentLimit(t *testing.T) {
	fixture := readSDK411StorageFixture(t)
	nw, hs := brc105NodeWalletWithHeaders(t)
	node := &brc105CountingNodeWallet{Interface: nw.Wallet()}
	identity, err := node.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	require.NoError(t, err)
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.Wallet = &storageActionWallet{Interface: node, t: t}
		c.IdentityPub = identity.PublicKey.ToDERHex()
	})
	uncertain := &storageLimitWallet{brc105CountingNodeWallet: node}
	uncertain.failNext.Store(true)
	f.srv.paymentGate.brc105.wallet = uncertain

	customer := payingClient(t, brc105BuiltValid)
	// Exercise large BEEF at verification, on disk and in the real toolbox
	// wallet. Use JSON whitespace to reach the exact SDK payment limit.
	customer.extra = []paidOut{{script: "006a" + strings.Repeat("00", 3<<20-4096)}}
	prev, err := hs.HashAtHeight(0)
	require.NoError(t, err)
	root, err := chainhash.NewHashFromStr(customer.payer.source.TxID().String())
	require.NoError(t, err)
	require.NoError(t, hs.AddHeaders(1, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, root, 0x1d00ffff, 1)}))

	for i, vector := range fixture.Vectors {
		t.Run(vector.Path, func(t *testing.T) {
			payment, _ := stagedMultipartPayment(t, customer, f.client.Transport, vector.Path, vector.Body)
			require.Greater(t, len(payment), brc105RecoveryMaxBytes)
			require.LessOrEqual(t, len(payment), maxBRC105MultipartPaymentBytes)
			payment += strings.Repeat(" ", maxBRC105MultipartPaymentBytes-len(payment))
			wireImage := strings.Replace(vector.Wire, fixture.Payment, payment, 1)
			client := multipartTestClient(customer, f.client.Transport, vector.ContentType)
			send := func() storageResultReply {
				t.Helper()
				resp, err := client.Fetch(t.Context(), "https://storage.invalid"+vector.Path, &authhttp.SimplifiedFetchRequestOptions{
					Method: http.MethodPost, Headers: map[string]string{"Content-Type": vector.ContentType}, Body: []byte(wireImage),
				})
				require.NoError(t, err)
				result, err := readStorageResult(resp)
				require.NoError(t, err)
				return result
			}
			if i == 0 {
				pending := send()
				require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
				require.Contains(t, pending.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
				require.Zero(t, node.insertions.Load())
			}
			result := send()
			require.Equal(t, http.StatusOK, result.status, result.body)
			assertStorageReplay(t, send(), result, nil)
			require.EqualValues(t, i+1, node.insertions.Load())
			if i == 0 {
				link, _ := resultUploadLink(t, result)
				require.Equal(t, http.StatusOK, storageDirectPut(t, f, link, []byte("SDK multipart storage fixture")).Code)
			}
		})
	}
}

type storageLimitWallet struct {
	*brc105CountingNodeWallet
	failNext atomic.Bool
}

func (w *storageLimitWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, originator string) (*wallet.InternalizeActionResult, error) {
	if w.failNext.Swap(false) {
		return nil, errors.New("insertion interrupted")
	}
	return w.brc105CountingNodeWallet.InternalizeAction(ctx, args, originator)
}

func TestStorageInvalidBodiesNeverOfferMultipartOrHeaderPayment(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	header := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	const upload = `{"fileSize":4,"retentionPeriod":60}`
	reserved, err := fetchStorageResult(t, header, "/upload", upload, "")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, reserved.status, reserved.body)
	link, _ := resultUploadLink(t, reserved)
	data := []byte("data")
	require.Equal(t, http.StatusOK, storageDirectPut(t, f, link, data).Code)
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))

	for _, route := range []struct {
		path, valid string
		invalid     []string
	}{
		{"/upload", upload, []string{"", "{}", `{"fileSize":-1,"retentionPeriod":60}`, `{"fileSize":4,"retentionPeriod":-1}`}},
		{"/renew", renew, []string{"", "{}", strings.Replace(renew, ":60", ":-1", 1)}},
	} {
		payment, _ := stagedMultipartPayment(t, customer, f.client.Transport, route.path, route.valid)
		for _, body := range route.invalid {
			for _, headerPayment := range []string{"", payment} {
				headers := make(map[string]string)
				if body != "" {
					headers["Content-Type"] = "application/json"
				}
				if headerPayment != "" {
					headers[HeaderBSVPayment] = headerPayment
				}
				reply, err := header.Fetch(t.Context(), "https://storage.invalid"+route.path, &authhttp.SimplifiedFetchRequestOptions{
					Method: http.MethodPost, Headers: headers, Body: []byte(body),
				})
				require.NoError(t, err)
				result, err := readStorageResult(reply)
				assertStorageNoPayableOffer(t, result, err)
			}
			innerType := "application/json"
			if body == "" {
				innerType = "" // SDK payment-only form
			}
			result, err := sendStorageMultipartType(t, f, customer, route.path, payment, body, innerType)
			assertStorageNoPayableOffer(t, result, err)
			if body == "" {
				result, err = sendStorageMultipartType(t, f, customer, route.path, payment, "", "application/octet-stream")
				assertStorageNoPayableOffer(t, result, err)
			}
		}
	}
	require.Len(t, f.wallet.internalized(), 1, "only the valid setup upload was charged")
}

func assertStorageNoPayableOffer(t *testing.T, reply storageResultReply, err error) {
	t.Helper()
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, reply.status, reply.body)
	require.Empty(t, reply.header.Get(headerBRC105Prefix))
	require.Empty(t, reply.header.Get(headerBRC105Transports))
}

func TestBRC105RenewalReplaysWithLongContentType(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	capture := &captureStorageResult{base: f.client.Transport}
	client := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	const upload = `{"fileSize":4,"retentionPeriod":60}`
	first, _ := payForStorageResult(t, client, capture, "/upload", upload)
	link, id := resultUploadLink(t, first)
	data := []byte("data")
	require.Equal(t, http.StatusOK, storageDirectPut(t, f, link, data).Code)
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))
	contentType := "application/" + strings.Repeat("&", 6000)
	send := func(contentType, payment string) storageResultReply {
		t.Helper()
		headers := map[string]string{"Content-Type": contentType}
		if payment != "" {
			headers[HeaderBSVPayment] = payment
		}
		resp, err := client.Fetch(t.Context(), "https://storage.invalid/renew", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: headers, Body: []byte(renew),
		})
		require.NoError(t, err)
		reply, err := readStorageResult(resp)
		require.NoError(t, err)
		return reply
	}
	capture.payment = ""
	settled := send(contentType, "")
	require.Equal(t, http.StatusOK, settled.status, settled.body)
	require.NotEmpty(t, capture.payment)
	payment := capture.payment
	replayed := send(contentType, payment)
	assertStorageReplay(t, replayed, settled, nil)
	changed := send("application/json", payment)
	require.Equal(t, http.StatusBadRequest, changed.status, changed.body)
	require.Contains(t, changed.body, "ERR_MALFORMED_PAYMENT")
	after, exists, err := f.store.Get(id)
	require.NoError(t, err)
	require.True(t, exists)
	require.Contains(t, settled.body, fmt.Sprintf(`"newExpiryTime":%d`, after.Expiry))
	require.Len(t, f.wallet.internalized(), 2)
}
