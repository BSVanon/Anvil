package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type storageResultReply struct {
	status int
	body   string
	header http.Header
}

func readStorageResult(response *http.Response) (storageResultReply, error) {
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return storageResultReply{response.StatusCode, string(body), response.Header.Clone()}, err
}

type captureStorageResult struct {
	base    http.RoundTripper
	drop    bool
	payment string
	reply   storageResultReply
}

func (d *captureStorageResult) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := d.base.RoundTrip(r)
	if err != nil || response.StatusCode != http.StatusOK || r.Header.Get(HeaderBSVPayment) == "" {
		return response, err
	}
	d.payment = r.Header.Get(HeaderBSVPayment)
	d.reply, err = readStorageResult(response)
	if err != nil {
		return nil, err
	}
	if d.drop {
		return nil, errors.New("paid response dropped")
	}
	response.Body = io.NopCloser(strings.NewReader(d.reply.body))
	return response, nil
}

func fetchStorageResult(t *testing.T, auth *authhttp.AuthFetch, path, body, payment string) (storageResultReply, error) {
	t.Helper()
	header := map[string]string{"Content-Type": "application/json"}
	if payment != "" {
		header[HeaderBSVPayment] = payment
	}
	response, err := auth.Fetch(t.Context(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Body: []byte(body), Headers: header,
	})
	if err != nil {
		return storageResultReply{}, err
	}
	return readStorageResult(response)
}

func TestStorageBRC105LostUploadAndRenewReplies(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	drop := &captureStorageResult{base: f.client.Transport, drop: true}
	capture := &captureStorageResult{base: f.client.Transport}
	dropping := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: drop}), authhttp.WithoutLogging())
	receiving := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	var charges int
	f.srv.beforeStorageCharge = func() { charges++ }
	data := []byte("pinned paid upload")
	hash := sha256.Sum256(data)
	upload := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60,"sha256":"%x"}`, len(data), hash)
	if _, err := fetchStorageResult(t, dropping, "/upload", upload, ""); err == nil || drop.payment == "" || drop.reply.status != http.StatusOK {
		t.Fatal("the paid upload reply was not dropped")
	}
	uploadPayment := drop.payment
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(uploadPayment), &envelope); err != nil {
		t.Fatal(err)
	}
	reserialized := fmt.Sprintf(`{"transaction":%s, "derivationSuffix":%s, "derivationPrefix":%s, "modeId":%s}`,
		envelope["transaction"], envelope["derivationSuffix"], envelope["derivationPrefix"], envelope["modeId"])
	replayed, err := fetchStorageResult(t, receiving, "/upload", upload, reserialized)
	assertStorageReplay(t, capture.reply, drop.reply, err)
	if charges != 1 || len(f.wallet.internalized()) != 1 || f.store.Status().Reserved != int64(len(data)) {
		t.Fatal("upload retry charged, inserted or reserved more than once")
	}
	// A one-byte pin change binds a different request. The base BRC-105
	// refusal for that exact, consumed prefix is 400.
	changed := strings.Replace(upload, fmt.Sprintf("%x", hash), strings.Repeat("a", 64), 1)
	assertStorageResultRefusal(t, receiving, "/upload", changed, uploadPayment, 400, "ERR_INVALID_DERIVATION_PREFIX")
	var original brc105PaymentEnvelope
	if err := json.Unmarshal([]byte(uploadPayment), &original); err != nil {
		t.Fatal(err)
	}
	original.DerivationSuffix = "YQ=="
	alteredSuffix, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	assertStorageResultRefusal(t, receiving, "/upload", upload, string(alteredSuffix), 400, "ERR_PAYMENT_FAILED")
	_, _, other := newKeyWallet(t)
	otherAuth := authhttp.New(other, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	assertStorageResultRefusal(t, otherAuth, "/upload", upload, uploadPayment, 400, "ERR_PAYMENT_FAILED")

	var grant struct{ UploadURL string }
	if json.Unmarshal([]byte(replayed.body), &grant) != nil || grant.UploadURL == "" {
		t.Fatal("the replay did not contain its upload authorization")
	}
	if put := storageDirectPut(t, f, grant.UploadURL, data); put.Code != http.StatusOK {
		t.Fatalf("PUT after replay = %d", put.Code)
	}
	link, err := url.Parse(grant.UploadURL)
	if err != nil {
		t.Fatal("invalid upload URL")
	}
	id := link.Query().Get("objectID")
	obj, ok, err := f.store.Get(id)
	if err != nil || !ok {
		t.Fatal("the replayed object ID was not stored")
	}
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))
	drop.payment = ""
	if _, err := fetchStorageResult(t, dropping, "/renew", renew, ""); err == nil || drop.payment == "" || drop.reply.status != http.StatusOK {
		t.Fatal("the paid renewal reply was not dropped")
	}
	_, err = fetchStorageResult(t, receiving, "/renew", renew, drop.payment)
	assertStorageReplay(t, capture.reply, drop.reply, err)
	after, ok, err := f.store.Get(id)
	if err != nil || !ok || after.Expiry != obj.Expiry+3600 || charges != 2 ||
		len(f.wallet.internalized()) != 2 || f.wallet.createCalls.Load() != 2 {
		t.Fatal("renewal retry charged, inserted or extended more than once")
	}
	assertStorageResultRefusal(t, receiving, "/renew", renew, uploadPayment, 400, "ERR_INVALID_DERIVATION_PREFIX")
}

func restartStorageResultsFixture(t *testing.T, f *storageUploadFixture, cfg ServerConfig, mode string, identities ...string) {
	t.Helper()
	restartStorageResultsWithOptions(t, f, cfg, f.store.Options(), mode, identities...)
}

func restartStorageResultsWithOptions(t *testing.T, f *storageUploadFixture, cfg ServerConfig, opts storage.Options, mode string, identities ...string) {
	t.Helper()
	f.srv.Close()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := NewServer(cfg)
	t.Cleanup(srv.Close)
	srv.SetStorageAccess(mode, identities)
	srv.SetStorage(store, store.Options())
	f.srv, f.store = srv, store
	f.client = &http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}}
}

func TestStoragePaidReplayAdmissionAfterRestart(t *testing.T) {
	for _, mode := range []string{config.AllowListed, config.AllowOperator} {
		t.Run(mode, func(t *testing.T) {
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
			data := []byte("paid admission replay")
			upload := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60}`, len(data))
			up, err := fetchStorageResult(t, auth, "/upload", upload, "")
			if err != nil || up.status != 200 || capture.payment == "" {
				t.Fatalf("paid upload = %d (%v)", up.status, err)
			}
			upPayment := capture.payment
			var grant struct{ UploadURL string }
			if json.Unmarshal([]byte(up.body), &grant) != nil {
				t.Fatal("invalid upload grant")
			}
			if put := storageDirectPut(t, f, grant.UploadURL, data); put.Code != http.StatusOK {
				t.Fatalf("PUT = %d", put.Code)
			}
			renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))
			ren, err := fetchStorageResult(t, auth, "/renew", renew, "")
			if err != nil || ren.status != 200 || capture.payment == upPayment {
				t.Fatalf("paid renewal = %d (%v)", ren.status, err)
			}
			renPayment := capture.payment
			restartStorageResultsFixture(t, f, cfg, mode)
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			assertStorageResultRefusal(t, auth, "/upload", upload, upPayment, 403, "ERR_STORAGE_NOT_ALLOWED")
			assertStorageResultRefusal(t, auth, "/renew", renew, renPayment, 403, "ERR_STORAGE_NOT_ALLOWED")
			// A miss still fails initial input validation before admission.
			assertStorageResultRefusal(t, auth, "/upload", "{}", upPayment, 400, "ERR_INVALID_SIZE")
			assertStorageResultRefusal(t, auth, "/renew", "{}", renPayment, 400, "ERR_MISSING_FIELDS")
			if mode == config.AllowOperator {
				cfg.Admin.OperatorKeys = []string{id}
				restartStorageResultsFixture(t, f, cfg, mode)
			} else {
				restartStorageResultsFixture(t, f, cfg, mode, id)
			}
			auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
			got, err := fetchStorageResult(t, auth, "/upload", upload, upPayment)
			assertStorageReplay(t, got, up, err)
			got, err = fetchStorageResult(t, auth, "/renew", renew, renPayment)
			assertStorageReplay(t, got, ren, err)
			if len(f.wallet.internalized()) != 2 {
				t.Fatal("replay inserted another payment")
			}
		})
	}
}

func TestStoragePaidReservationRestoredBeforeReplay(t *testing.T) {
	var cfg ServerConfig
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
	customer := payingClient(t, brc105BuiltValid)
	capture := &captureStorageResult{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	data := []byte("replayable upload")
	upload := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60,"sha256":"%x"}`, len(data), sha256.Sum256(data))
	first, err := fetchStorageResult(t, auth, "/upload", upload, "")
	if err != nil || first.status != http.StatusOK || capture.payment == "" {
		t.Fatalf("paid upload = %d (%v)", first.status, err)
	}
	restartStorageResultsFixture(t, f, cfg, config.AllowOpen)
	if reserved := f.store.Status().Reserved; reserved != int64(len(data)) {
		t.Fatalf("restored reserved bytes = %d", reserved)
	}
	auth = authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	replayed, err := fetchStorageResult(t, auth, "/upload", upload, capture.payment)
	assertStorageReplay(t, replayed, first, err)
	var grant struct{ UploadURL string }
	if json.Unmarshal([]byte(replayed.body), &grant) != nil || grant.UploadURL == "" {
		t.Fatal("missing upload authorization")
	}
	wrong := []byte(strings.Repeat("x", len(data)))
	if put := storageDirectPut(t, f, grant.UploadURL, wrong); put.Code != http.StatusBadRequest || codeOf(t, put) != "ERR_HASH_MISMATCH" {
		t.Fatalf("restored pin mismatch = %d %s", put.Code, put.Body.String())
	}
	if put := storageDirectPut(t, f, grant.UploadURL, data); put.Code != http.StatusOK {
		t.Fatalf("restored PUT = %d %s", put.Code, put.Body.String())
	}
	restartStorageResultsFixture(t, f, cfg, config.AllowOpen)
	if put := storageDirectPut(t, f, grant.UploadURL, data); put.Code != http.StatusGone || codeOf(t, put) != "ERR_UPLOAD_EXPIRED" {
		t.Fatalf("used PUT = %d %s", put.Code, put.Body.String())
	}
	if f.store.Status().Reserved != 0 || len(f.wallet.internalized()) != 1 {
		t.Fatal("used reservation returned or payment was inserted again")
	}
}

func assertStorageReplay(t *testing.T, got, want storageResultReply, err error) {
	t.Helper()
	if err != nil || got.status != want.status || got.body != want.body ||
		got.header.Get(headerBRC105Paid) == "" || got.header.Get(headerBRC105Paid) != want.header.Get(headerBRC105Paid) ||
		got.header.Get("Content-Type") != want.header.Get("Content-Type") {
		t.Fatalf("paid reply differed on retry, status %d, error %v", got.status, err)
	}
}

func assertStorageResultRefusal(t *testing.T, auth *authhttp.AuthFetch, path, body, payment string, status int, code string) {
	t.Helper()
	got, err := fetchStorageResult(t, auth, path, body, payment)
	var refusal codedError
	if err != nil || got.status != status || json.Unmarshal([]byte(got.body), &refusal) != nil || refusal.Code != code {
		t.Fatalf("replay miss at %s = %d %s (%v), want %d %s", path, got.status, refusal.Code, err, status, code)
	}
}

func TestCustomerStorageHashPin(t *testing.T) {
	f := newStorageUploadFixture(t)
	_, _, customer := newKeyWallet(t)
	want, wrong := []byte("good"), []byte("bad!")
	hash := sha256.Sum256(want)
	pin := hex.EncodeToString(hash[:])
	payload := map[string]any{"fileSize": len(want), "retentionPeriod": 60, "sha256": strings.ToUpper(pin)}
	status, grant := storageAuthFetch(t, f, customer, http.MethodPost, "/upload", payload)
	if status != http.StatusOK {
		t.Fatalf("pinned upload = %d", status)
	}
	link := grant["uploadURL"].(string)
	mismatch := storageDirectPut(t, f, link, wrong)
	if mismatch.Code != http.StatusBadRequest || codeOf(t, mismatch) != "ERR_HASH_MISMATCH" ||
		f.store.Status().Reserved != int64(len(want)) {
		t.Fatalf("mismatch = %d %s, reservation was expected to survive", mismatch.Code, codeOf(t, mismatch))
	}
	if match := storageDirectPut(t, f, link, want); match.Code != http.StatusOK {
		t.Fatalf("matching retry = %d", match.Code)
	}

	if err := f.store.BlockHash(pin); err != nil {
		t.Fatal(err)
	}
	status, refusal := storageAuthFetch(t, f, customer, http.MethodPost, "/upload", payload)
	if status != http.StatusForbidden || refusal["code"] != "ERR_HASH_BLOCKED" || f.store.Status().Reserved != 0 {
		t.Fatalf("blocked upload = %d %v", status, refusal["code"])
	}
	for _, invalid := range []any{"abc", strings.Repeat("g", 64), " " + pin, 123, nil} {
		payload["sha256"] = invalid
		status, refusal = storageAuthFetch(t, f, customer, http.MethodPost, "/upload", payload)
		if status != http.StatusBadRequest || refusal["code"] != "ERR_INVALID_HASH" {
			t.Fatalf("malformed pin = %d %v", status, refusal["code"])
		}
	}
	for _, present := range []bool{false, true} {
		delete(payload, "sha256")
		if present {
			payload["sha256"] = ""
		}
		status, grant = storageAuthFetch(t, f, customer, http.MethodPost, "/upload", payload)
		if status != http.StatusOK {
			t.Fatalf("unpinned upload = %d", status)
		}
		if put := storageDirectPut(t, f, grant["uploadURL"].(string), wrong); put.Code != http.StatusOK {
			t.Fatalf("unpinned PUT = %d", put.Code)
		}
	}
}
