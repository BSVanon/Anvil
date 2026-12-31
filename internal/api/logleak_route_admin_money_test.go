package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/testlog"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/script"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakAdminMoneyError(status int, message string) logLeakResponseContract {
	return logLeakJSONContract(status, logLeakErrorJSON(message)).withHeaders(brc31Headers.header(false))
}

func logLeakAdminWalletDeposit(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
	srv, nw, hs := logLeakNodeWallet(t, s.Form, t.TempDir())
	srv.walletDepositor = nw
	args, txid := logLeakWalletPayment(t, s, hs, nw)
	failure := ""
	if refused {
		failure = s.Upstream
	}
	arc := logLeakWalletARC(t, failure)
	require.Zero(t, logLeakWalletBalance(t, nw))
	return logLeakMoneyCall{
		server: srv, body: logLeakMarshal(t, args), visits: func() int { return int(arc.calls.Load()) },
		refusal: logLeakAdminMoneyError(http.StatusServiceUnavailable, string(anvilwallet.DepositUnavailable)), refusalVisits: 1,
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			require.EqualValues(t, 1, arc.calls.Load())
			require.Equal(t, txid, arc.tx.Load().TxID().String())
			require.EqualValues(t, logLeakWalletFunding, logLeakWalletBalance(t, nw))
			requireLogLeakRecorderJSON(t, w, logLeakMarshal(t, anvilwallet.DepositResult{
				TxID: txid, Satoshis: logLeakWalletFunding, DefaultBalance: logLeakWalletFunding,
			}))
			sats := strconv.Itoa(logLeakWalletFunding)
			return map[string]string{"txid": txid, "satoshis": sats, "default_balance": sats}
		},
	}
}

func logLeakAdminWalletWithdraw(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
	withdraw := &fakeEarningsWithdrawer{}
	if refused {
		withdraw.err = errors.New(s.Upstream)
	}
	srv := NewServer(ServerConfig{AuthToken: s.Form, Earnings: EarningsServerConfig{Withdrawer: withdraw}})
	t.Cleanup(srv.Close)
	key, _, _ := newKeyWallet(t)
	addr, err := script.NewAddressFromPublicKey(key.PubKey(), chainnet.Active().MainnetAddresses())
	require.NoError(t, err)
	address := addr.AddressString
	s.RegisterExact("withdraw address", address)
	const txid = "withdrawal-tx"
	source := strings.Repeat("1", 64) + ":0"
	s.RegisterExact("withdraw txid", txid)
	s.RegisterExact("withdraw source", source)
	return logLeakMoneyCall{
		server: srv, body: fmt.Sprintf(`{"address":%q}`, address), visits: func() int { return withdraw.calls },
		refusal: logLeakAdminMoneyError(http.StatusBadRequest, "withdrawal could not be completed"), refusalVisits: 1,
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			require.Equal(t, 1, withdraw.calls)
			require.Equal(t, anvilwallet.WithdrawRequest{Address: address}, withdraw.request)
			requireLogLeakRecorderJSON(t, w, logLeakMarshal(t, anvilwallet.WithdrawResult{
				TxID: txid, Satoshis: 980, FeeSatoshis: 20, Destination: address, Source: source,
			}))
			return map[string]string{"txid": txid, "destination": address, "source": source}
		},
	}
}

func logLeakAdminStorageFixture(t *testing.T, token string) *storageUploadFixture {
	t.Helper()
	return newStorageUploadFixtureWithServer(t, nil, nil, func(cfg *ServerConfig) {
		cfg.AuthToken = token
	})
}

func logLeakAdminStorageDelete(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
	f := logLeakAdminStorageFixture(t, s.Form)
	decoy := putStorageFile(t, f.store, s.Path, "text/plain", []byte(s.Upstream), 113)
	s.RegisterExact("decoy object id", decoy.ID)
	s.RegisterExact("decoy object hash", decoy.Hash)
	var obj filestorage.Object
	logLeakFreshWrite(func(fresh string) {
		s.RegisterExact("fresh object content", fresh)
		obj = putStorageFile(t, f.store, f.nodeHex, "text/plain", []byte(s.Body+fresh), 137)
		s.RegisterExact("target object id", obj.ID)
		s.RegisterExact("target object hash", obj.Hash)
		keep, err := f.store.AdvertiseObject(t.Context(), f.srv.storageInstalled().advertiser, obj.ID)
		require.NoError(t, err)
		require.True(t, keep)
	}).beforeRequest()
	signs := f.wallet.signCalls.Load()
	visits := func() int { return int(f.wallet.signCalls.Load() - signs) }
	target := obj.ID
	if refused {
		var err error
		target, err = filestorage.NewObjectID()
		require.NoError(t, err)
		s.RegisterExact("missing object id", target)
	}
	return logLeakMoneyCall{
		server: f.srv, body: fmt.Sprintf(`{"target":%q}`, target), visits: visits,
		refusal: logLeakCodedError(http.StatusNotFound, "ERR_NOT_FOUND", "No stored file matches this target.").withHeaders(brc31Headers.header(false)),
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			require.Equal(t, 1, visits(), "wallet advert revocations")
			_, found, err := f.store.Get(obj.ID)
			require.NoError(t, err)
			require.False(t, found)
			got, found, err := f.store.Get(decoy.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, decoy.Hash, got.Hash)
			requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"status":"success","objectID":%q}`, obj.ID))
			return map[string]string{"objectID": obj.ID}
		},
	}
}

func logLeakAdminStoragePull(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
	f := logLeakAdminStorageFixture(t, s.Form)
	const retention = 233
	content := []byte(s.Body + " " + s.Upstream + strings.Repeat("x", 9137))
	hash := sha256.Sum256(content)
	hashHex := hex.EncodeToString(hash[:])
	s.RegisterExact("pulled content hash", hashHex)
	s.RegisterExact("pull retention", strconv.Itoa(retention))
	s.RegisterExact("pulled size", strconv.Itoa(len(content)))
	source := "https://public.example/" + s.Path
	var calls int
	reader := &countingPullBody{reader: strings.NewReader(string(content))}
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, source, r.URL.String())
		if refused {
			return pullResponse(http.StatusBadGateway, []byte(s.Upstream), -1), nil
		}
		answer := pullResponse(http.StatusOK, content, int64(len(content)))
		answer.Header.Set("Content-Type", "text/plain")
		answer.Body = reader
		return answer, nil
	}))
	uhrp, err := sdkstorage.GetURLForHash(hash[:])
	require.NoError(t, err)
	s.RegisterExact("pulled content URL", uhrp)
	return logLeakMoneyCall{
		server: f.srv, body: fmt.Sprintf(`{"sourceURL":%q,"sha256":%q,"retentionPeriod":%d}`, source, hashHex, retention),
		visits: func() int { return calls }, refusalVisits: 1,
		refusal: logLeakCodedError(http.StatusBadGateway, "ERR_PULL_SOURCE", "The pull source did not return content directly.").
			withHeaders(brc31Headers.header(false)),
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			require.Equal(t, 1, calls)
			require.Positive(t, reader.reads)
			require.EqualValues(t, 1, f.wallet.createCalls.Load(), "wallet advert mints")
			objects, _, err := f.store.List("", false, 10)
			require.NoError(t, err)
			require.Len(t, objects, 1)
			obj := objects[0]
			require.Equal(t, hashHex, obj.Hash)
			file, _, ok, err := f.store.OpenContent(obj.ID)
			require.NoError(t, err)
			require.True(t, ok)
			defer file.Close()
			stored, err := io.ReadAll(file)
			require.NoError(t, err)
			require.Equal(t, content, stored)
			s.RegisterExact("pulled object id", obj.ID)
			requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"status":"success","objectID":%q,"uhrpUrl":%q,"size":%d}`, obj.ID, uhrp, len(content)))
			return map[string]string{"objectID": obj.ID, "uhrpUrl": uhrp, "size": strconv.Itoa(len(content))}
		},
	}
}

func logLeakAdminStorageUpload(t *testing.T, s *testlog.Sentinels, _ bool) logLeakMoneyCall {
	f := logLeakAdminStorageFixture(t, s.Form)
	const size, retention = 9473, 347
	sizeText := strconv.Itoa(size)
	s.RegisterExact("upload file size", sizeText)
	s.RegisterExact("upload retention", strconv.Itoa(retention))
	visits := func() int { return int(f.store.Status().Reserved) / size }
	return logLeakMoneyCall{
		server: f.srv, body: fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":%d,"sha256":%q}`, size, retention, s.TxID),
		visits: visits, refusal: logLeakAdminMoneyError(http.StatusUnauthorized, "authentication required"),
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			var answer struct{ UploadURL string }
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
			parsed, err := url.Parse(answer.UploadURL)
			require.NoError(t, err)
			id := parsed.Query().Get("objectID")
			require.True(t, filestorage.ValidObjectID(id))
			res, ok := f.store.Reservation(id)
			require.True(t, ok)
			require.EqualValues(t, size, res.Size)
			require.EqualValues(t, retention, res.RetentionMinutes)
			require.Equal(t, s.TxID, res.ExpectedHash)
			require.Equal(t, f.nodeHex, res.Uploader)
			require.EqualValues(t, size, f.store.Status().Reserved)
			expiry := f.clock.Now().Add(retention * time.Minute).UTC()
			require.Equal(t, expiry, res.UploadExpiry)
			expiryText := expiry.Format("2006-01-02T15:04:05.000Z")
			mac, err := f.wallet.CreateHMAC(t.Context(), sdk.CreateHMACArgs{
				EncryptionArgs: sdk.EncryptionArgs{
					ProtocolID: storageUploadProtocol, KeyID: "1", Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
				},
				Data: []byte(storageUploadString(size, id, expiryText, f.nodeHex)),
			}, "")
			require.NoError(t, err)
			query := url.Values{
				"fileSize": {sizeText}, "objectID": {id}, "expiry": {expiryText},
				"uploader": {f.nodeHex}, "hmac": {hex.EncodeToString(mac.HMAC[:])},
			}
			want := f.srv.publicURL + "/put?" + query.Encode()
			s.RegisterExact("upload object id", id)
			s.RegisterExact("signed upload URL", want)
			s.RegisterExact("upload hmac", query.Get("hmac"))
			s.RegisterExact("upload uploader", f.nodeHex)
			requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"status":"success","uploadURL":%q,"requiredHeaders":{},"amount":0,"description":"File can now be uploaded."}`, want))
			return map[string]string{"uploadURL": want}
		},
	}
}
