package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/testlog"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const logLeakStorageSize, logLeakStorageTerm, logLeakRenewTerm = 4219, 43193, 86389

func logLeakStorage(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(operation == "upload", func(c *logLeakBoxCall, success bool) int {
		t := c.t
		netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
			t.Error("unexpected storage provider call")
			return nil, fmt.Errorf("unexpected provider call for %s", r.Method)
		}))
		clock := &logLeakReadClock{}
		f := newPaidStorageFixtureConfigured(t, paidStorageRate, func(options *filestorage.Options) {
			clock.now = options.Now
			options.Now = clock.read
		}, nil)
		if c.inner {
			f.srv.publicURL = "https://node.invalid"
		}
		client := payingClient(t, brc105BuiltValid)
		key, err := client.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		require.NoError(t, err)
		identity := key.PublicKey.ToDERHex()
		c.s.RegisterExact("storage payer identity", identity)
		c.s.RegisterExact("file size", strconv.Itoa(logLeakStorageSize))
		c.s.RegisterExact("retention minutes", strconv.Itoa(logLeakStorageTerm))
		c.s.RegisterExact("additional minutes", strconv.Itoa(logLeakRenewTerm))

		switch operation {
		case "upload":
			if !success {
				size := -logLeakStorageSize
				c.s.RegisterExact("invalid file size", strconv.Itoa(size))
				before := logLeakBoxCounter(counters.Paid.Name())
				answer := c.request(f.srv, client, http.MethodPost, "/upload", logLeakBoxMarshal(t,
					logLeakBoxJSON{"fileSize": size, "retentionPeriod": logLeakStorageTerm}), nil)
				c.refuse(answer, logLeakCodedError(400, "ERR_INVALID_SIZE", "The file size must be a positive integer within this node's limit."), nil)
				require.Equal(t, before, logLeakBoxCounter(counters.Paid.Name()))
				require.Zero(t, f.store.Status().Reserved)
				return 0
			}
			answer, want, _ := logLeakIssueUpload(c, f, client, identity)
			c.accept(answer, want)
		case "put":
			logLeakPut(c, f, client, identity, success)
		case "renew":
			return logLeakRenew(c, f, client, identity, clock, success)
		}
		if !success {
			return 0
		}
		return 1
	})
}

func logLeakStorageQuote(c *logLeakBoxCall, f *storageUploadFixture, size, retention int64) int64 {
	c.t.Helper()
	answer := c.request(f.srv, nil, http.MethodPost, "/quote",
		logLeakBoxMarshal(c.t, logLeakBoxJSON{"fileSize": size, "retentionPeriod": retention}), nil)
	checkLogLeak(c.t, c.id+"/quote", append(c.s.InHeaders(answer.header), c.s.Find("quote body", string(answer.body))...))
	require.Equal(c.t, []string{"application/json"}, answer.header.Values("Content-Type"))
	return decodeStorageQuote(c.t, answer.code, answer.body)
}

func logLeakIssueUpload(c *logLeakBoxCall, f *storageUploadFixture, client wallet.Interface, identity string) (queueAnswer, logLeakBoxJSON, *url.URL) {
	t := c.t
	t.Helper()
	price := logLeakStorageQuote(c, f, logLeakStorageSize, logLeakStorageTerm)
	before := f.store.Status().Reserved
	answer := logLeakStoragePay(c, f, client, "/upload", logLeakBoxJSON{
		"fileSize": logLeakStorageSize, "retentionPeriod": logLeakStorageTerm,
	}, price)
	wireURL := logLeakBoxResponseField(t, answer, "uploadURL")
	putURL := parseLogLeakUploadURL(c, wireURL)
	q := putURL.Query()
	require.Len(t, q, 5)
	require.Equal(t, "https", putURL.Scheme)
	require.Equal(t, strings.TrimPrefix(f.srv.publicURL, "https://"), putURL.Host)
	require.Equal(t, "/put", putURL.EscapedPath())
	require.Equal(t, []string{strconv.Itoa(logLeakStorageSize)}, q["fileSize"])
	require.Equal(t, []string{identity}, q["uploader"])
	reservation, ok := f.store.Reservation(q.Get("objectID"))
	require.True(t, ok)
	require.Equal(t, []string{reservation.ID}, q["objectID"])
	require.Equal(t, identity, reservation.Uploader)
	require.EqualValues(t, logLeakStorageSize, reservation.Size)
	require.Equal(t, f.clock.Now().Add(logLeakStorageTerm*time.Minute).UTC(), reservation.UploadExpiry)
	require.Equal(t, []string{reservation.UploadExpiry.UTC().Format("2006-01-02T15:04:05.000Z")}, q["expiry"])
	require.Len(t, q["hmac"], 1)
	require.True(t, f.srv.verifyStorageHMAC(httptest.NewRequestWithContext(t.Context(), http.MethodPut, wireURL, nil),
		storageUploadString(reservation.Size, reservation.ID, q.Get("expiry"), identity), q.Get("hmac")))
	require.EqualValues(t, before+logLeakStorageSize, f.store.Status().Reserved)
	for _, name := range []string{"objectID", "expiry", "hmac"} {
		c.s.RegisterExact("upload grant "+name, q.Get(name))
	}
	c.s.RegisterExact("signed upload URL", wireURL)
	want := logLeakBoxJSON{
		"status": "success", "uploadURL": wireURL, "requiredHeaders": map[string]string{},
		"amount": price, "description": "File can now be uploaded.",
	}
	return answer, want, putURL
}

func parseLogLeakUploadURL(c *logLeakBoxCall, wireURL string) *url.URL {
	c.t.Helper()
	putURL, err := url.Parse(wireURL)
	require.NoError(c.t, err)
	require.NotContains(c.t, wireURL, "#", "upload URL fragment")
	return putURL
}

func logLeakPut(c *logLeakBoxCall, f *storageUploadFixture, client wallet.Interface, identity string, success bool) {
	t := c.t
	t.Helper()
	issued, want, putURL := logLeakIssueUpload(c, f, client, identity)
	requireLogLeakJSONEq(t, logLeakBoxMarshal(t, want), string(issued.body))
	checkLogLeak(t, c.id+"/reservation headers", logLeakSignedResponseFindings(c.s, issued.header, c.signedPeerNonce))
	data := []byte(c.s.Body + strings.Repeat("x", logLeakStorageSize-len(c.s.Body)))
	registerLogLeakBinaryRequest(&c.s, data)
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	c.s.RegisterExact("uploaded file hash", hash)
	q := putURL.Query()
	id := q.Get("objectID")
	if !success {
		q.Set("hmac", c.s.TxID)
		putURL.RawQuery = q.Encode()
	}
	before := logLeakBoxCounter(counters.Paid.Name())
	answer := c.request(f.srv, nil, http.MethodPut, putURL.RequestURI(), string(data),
		http.Header{"Content-Type": {"application/octet-stream"}})
	require.Equal(t, before, logLeakBoxCounter(counters.Paid.Name()), "PUT uses the already-paid reservation")
	stored, ok, err := f.store.Get(id)
	require.NoError(t, err)
	if !success {
		require.False(t, ok)
		_, reserved := f.store.Reservation(id)
		require.True(t, reserved)
		contract := logLeakCodedError(401, "ERR_INVALID_HMAC", "Invalid upload authorization.").withHeaders(uploadHeaders.header(false))
		c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
		contract.check(t, answer.code, answer.header, string(answer.body), c.s)
		return
	}
	require.True(t, ok)
	require.Equal(t, hash, stored.Hash)
	require.Equal(t, identity, stored.Uploader)
	registerLogLeakAdvert(c, stored.AdvertOutpoint)
	_, reserved := f.store.Reservation(id)
	require.False(t, reserved)
	c.accept(answer, logLeakBoxJSON{"status": "success"})
}

func logLeakRenew(c *logLeakBoxCall, f *storageUploadFixture, client wallet.Interface, identity string, clock *logLeakReadClock, success bool) int {
	t := c.t
	t.Helper()
	var before, decoy filestorage.Object
	var resource string
	fresh := logLeakFreshWrite(func(marker string) {
		data := []byte(marker + c.s.Body + strings.Repeat("x", logLeakStorageSize-len(marker)-len(c.s.Body)))
		c.s.RegisterExact("fresh file content", string(data))
		resource = storageTestURL(t, data)
		c.s.RegisterExact("fresh file UHRP URL", resource)
		decoy = putStorageFile(t, f.store, f.opHex, "application/octet-stream", data, logLeakRenewTerm)
		registerLogLeakStorageObject(c, decoy)
		if success {
			before = putStorageFile(t, f.store, identity, "application/octet-stream", data, logLeakStorageTerm)
			ok, err := f.store.AdvertiseObject(t.Context(), f.srv.storageInstalled().advertiser, before.ID)
			require.NoError(t, err)
			require.True(t, ok)
			before, ok, err = f.store.Get(before.ID)
			require.NoError(t, err)
			require.True(t, ok)
			registerLogLeakStorageObject(c, before)
		}
	})
	fresh.beforeRequest()
	clock.arm((*filestorage.Store).FindByHash)
	payload := logLeakBoxJSON{"uhrpUrl": resource, "additionalMinutes": logLeakRenewTerm}
	const path = "/renew"
	if !success {
		paid := logLeakBoxCounter(counters.Paid.Name())
		answer := c.request(f.srv, client, http.MethodPost, path, logLeakBoxMarshal(t, payload), nil)
		clock.witness(t, 1)
		require.Equal(t, paid, logLeakBoxCounter(counters.Paid.Name()))
		c.refuse(answer, logLeakCodedError(404, "ERR_OLD_ADVERTISEMENT_NOT_FOUND", "The old advertisement was not found."), nil)
		return 0
	}
	price := logLeakStorageQuote(c, f, before.Size, logLeakRenewTerm)
	expiry := before.Expiry + int64(logLeakRenewTerm)*60
	c.s.RegisterExact("renewed expiry", strconv.FormatInt(expiry, 10))
	answer := logLeakStoragePay(c, f, client, path, payload, price)
	// The SDK sends the unpaid quote request and then the paid retry.
	clock.witness(t, 2)
	after, ok, err := f.store.Get(before.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, expiry, after.Expiry)
	require.NotEqual(t, before.AdvertOutpoint, after.AdvertOutpoint)
	registerLogLeakAdvert(c, after.AdvertOutpoint)
	other, ok, err := f.store.Get(decoy.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, decoy, other)
	c.accept(answer, logLeakBoxJSON{"status": "success", "prevExpiryTime": before.Expiry, "newExpiryTime": expiry, "amount": price})
	return 1
}

func registerLogLeakStorageObject(c *logLeakBoxCall, obj filestorage.Object) {
	for field, value := range map[string]string{
		"object ID": obj.ID, "object hash": obj.Hash, "object owner": obj.Uploader,
		"advert outpoint": obj.AdvertOutpoint, "object expiry": strconv.FormatInt(obj.Expiry, 10),
	} {
		c.s.RegisterExact(field, value)
	}
}

func registerLogLeakAdvert(c *logLeakBoxCall, value string) {
	c.t.Helper()
	outpoint, err := transaction.OutpointFromString(value)
	require.NoError(c.t, err)
	c.s.RegisterExact("advert txid", outpoint.Txid.String())
	c.s.RegisterExact("advert outpoint", value)
	c.s.RegisterExact("advert outpoint", outpoint.OrdinalString())
}

func logLeakStoragePay(c *logLeakBoxCall, f *storageUploadFixture, client wallet.Interface, path string, payload logLeakBoxJSON, price int64) queueAnswer {
	t := c.t
	t.Helper()
	var offer queueAnswer
	var paymentPrefix, payeeScript string
	c.wrapSignedTransport = func(next http.RoundTripper) http.RoundTripper {
		return testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
			if payment := r.Header.Get(HeaderBSVPayment); payment != "" {
				envelope, err := decodeBRC105Payment(payment)
				if err != nil {
					return nil, err
				}
				beef := parseBRC105Transaction(envelope.Transaction)
				if beef == nil {
					return nil, fmt.Errorf("fixture payment is not Atomic BEEF")
				}
				paymentPrefix = envelope.DerivationPrefix
				for _, value := range []string{
					payment, paymentPrefix, envelope.DerivationSuffix, hex.EncodeToString(envelope.Transaction), beef.Tx.TxID().String(),
				} {
					c.s.RegisterExact("BRC-105 request payment", value)
				}
			}
			res, err := next.RoundTrip(r)
			if err == nil && r.URL.Path == path && res.StatusCode == http.StatusPaymentRequired {
				// The fixture starts with an empty ledger. Read the derived script
				// saved by issueDirectPayees before AuthFetch retries with payment.
				issued, scanErr := f.srv.paymentGate.paymentScripts.ScanCandidates(time.Now())
				if scanErr != nil {
					return nil, scanErr
				}
				if len(issued) != 1 || issued[0].ScriptHex == "" {
					return nil, fmt.Errorf("402 fixture expected one derived payee script")
				}
				payeeScript = issued[0].ScriptHex
				c.s.RegisterExact("direct payment locking script", payeeScript)
				body, readErr := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if readErr != nil {
					return nil, readErr
				}
				res.Body = io.NopCloser(bytes.NewReader(body))
				offer = queueAnswer{code: res.StatusCode, header: res.Header.Clone(), body: body}
			}
			return res, err
		})
	}
	defer func() { c.wrapSignedTransport = nil }()
	before := logLeakBoxCounter(counters.Paid.Name())
	settled := len(f.wallet.internalized())
	answer := c.request(f.srv, client, http.MethodPost, path, logLeakBoxMarshal(t, payload), nil)
	require.NotEmpty(t, paymentPrefix)
	lockingScript, err := script.NewFromHex(payeeScript)
	require.NoError(t, err)
	require.True(t, lockingScript.IsP2PKH())
	headers := brc31Headers.header(c.inner)
	headers.Set(headerBRC105Sats, strconv.FormatInt(price, 10))
	headers.Set(headerBRC105Version, authhttp.PaymentVersion)
	headers.Set(headerBRC105Prefix, paymentPrefix)
	headers.Set(headerBRC105Transports, "header, multipart")
	headers.Set("Access-Control-Expose-Headers", corsPaidExposedHeaders+", "+headerBRC105Transports)
	logLeakJSONContract(402, logLeakBoxMarshal(t, directPaymentOffer{
		AmountSats: int(price), PayeeLockingScriptHex: payeeScript,
		Accepts: []string{HeaderBSVPayment}, Code: codePaymentRequired,
	})).withHeaders(headers, logLeakAuthResponseHeaders...).
		check(t, offer.code, offer.header, string(offer.body), c.s)
	offer.header.Del(headerBRC105Prefix)
	bodyFindings := logLeakBodyWithValues(c.s, offer.body, map[string]string{"payee_locking_script_hex": payeeScript})
	checkLogLeak(t, c.id+"/payment offer", append(logLeakSignedResponseFindings(c.s, offer.header, c.signedPeerNonce), bodyFindings...))
	require.Equal(t, before+1, logLeakBoxCounter(counters.Paid.Name()))
	require.Equal(t, []uint64{uint64(price)}, f.wallet.internalized()[settled:])
	return answer
}
