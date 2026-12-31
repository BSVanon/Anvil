package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// paidStorageRate prices 4 KiB for a month well above the advert floor.
const paidStorageRate = 100_000_000

// newPaidStorageFixture is a storage node that charges customers: the
// configured rate, a payee script and a data dir, so its payment gate exists
// and takes BRC-105 (the stock uploader's payment). As the node wiring does
// (cmd/anvil), the upload and renewal routes are listed at the advert floor.
func newPaidStorageFixture(t *testing.T, rate int64) *storageUploadFixture {
	return newPaidStorageFixtureWithConfig(t, rate, nil)
}

func newPaidStorageFixtureWithConfig(t *testing.T, rate int64, configure func(*ServerConfig)) *storageUploadFixture {
	t.Helper()
	return newPaidStorageFixtureConfigured(t, rate, nil, configure)
}

func newPaidStorageFixtureConfigured(t *testing.T, rate int64, mutate func(*filestorage.Options), configure func(*ServerConfig)) *storageUploadFixture {
	t.Helper()
	floor := int(filestorage.AdvertFeeFloor("https://storage.invalid"))
	return newStorageUploadFixtureWithServer(t, nil,
		func(o *filestorage.Options) {
			o.PricePerGBMonthSats = rate
			if mutate != nil {
				mutate(o)
			}
		},
		func(cfg *ServerConfig) {
			cfg.DataDir = t.TempDir()
			cfg.PayeeScriptHex = testPayeeScript(t)
			if rate > 0 {
				cfg.EndpointPrices = map[string]int{"/upload": floor, "/renew": floor}
			}
			*cfg = withEarnings(t, *cfg)
			if configure != nil {
				configure(cfg)
			}
		})
}

// stockStorageUploader is the go-sdk storage uploader pointed at the fixture
// through its in-process client, paying with client.
func stockStorageUploader(t *testing.T, f *storageUploadFixture, client sdkwallet.Interface) *sdkstorage.Uploader {
	t.Helper()
	up, err := sdkstorage.NewUploader(sdkstorage.UploaderConfig{StorageURL: "https://storage.invalid", Wallet: client},
		sdkstorage.WithAuthFetcher(authhttp.New(client, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())),
		sdkstorage.WithUploaderClient(f.client))
	if err != nil {
		t.Fatal(err)
	}
	return up
}

// payingClient is a customer wallet that pays BRC-105 challenges as the
// stock client does, building each payment from its own funds.
func payingClient(t *testing.T, mode brc105BuiltOutputMode) *brc105BuildingWallet {
	t.Helper()
	return &brc105BuildingWallet{Interface: sdkwallet.NewTestWalletForRandomKey(t), payer: newBRC121Payer(), mode: mode}
}

// refusingClient fails the test if anything asks it to pay.
type refusingClient struct {
	sdkwallet.Interface
	t *testing.T
}

func (c refusingClient) CreateAction(context.Context, sdkwallet.CreateActionArgs, string) (*sdkwallet.CreateActionResult, error) {
	c.t.Error("a subsidized upload asked the customer wallet to pay")
	return nil, errors.New("no payment")
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	return data
}

// quotedPrice is what POST /quote answers for size and retention, which the
// stock uploader never calls: the test's independent view of the price.
func quotedPrice(t *testing.T, f *storageUploadFixture, size, retention int64) int64 {
	t.Helper()
	w := storageRequest(t, f.srv, http.MethodPost, "/quote", `{"fileSize":`+strconv.FormatInt(size, 10)+`,"retentionPeriod":`+strconv.FormatInt(retention, 10)+`}`,
		map[string]string{"Content-Type": "application/json"})
	return decodeStorageQuote(t, w.Code, w.Body.Bytes())
}

func decodeStorageQuote(t *testing.T, code int, body []byte) int64 {
	t.Helper()
	var quote struct {
		Quote *int64 `json:"quote"`
	}
	if err := decodeStrict(body, &quote); code != http.StatusOK || err != nil || quote.Quote == nil {
		t.Fatalf("quote = %d %s (%v)", code, body, err)
	}
	return *quote.Quote
}

// cdnBytes fetches GET /cdn/{objectID} and checks the SHA-256 of what comes
// back against the uhrp:// URL.
func cdnBytes(t *testing.T, f *storageUploadFixture, objectID, uhrpURL string) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://storage.invalid/cdn/"+url.PathEscape(objectID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /cdn = %d %s", w.Code, w.Body.String())
	}
	sum := sha256.Sum256(w.Body.Bytes())
	if got, err := sdkstorage.GetURLForHash(sum[:]); err != nil || got != uhrpURL {
		t.Fatalf("/cdn bytes hash to %s (%v), want %s", got, err, uhrpURL)
	}
	return w.Body.Bytes()
}

// The stock StorageUploader uploads random bytes and pays the quoted price
// (bytes times retention at the configured rate) through the node's BRC-105
// gate; PUT /put takes the bytes, /cdn serves them with a SHA-256 matching
// the uhrp:// URL, and the stock StorageDownloader fetches and verifies them.
func TestStockUploaderPaysQuotedPriceAndCDNServesHash(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	data := randomBytes(t, 4096)
	price := quotedPrice(t, f, int64(len(data)), 43200)
	if floor := filestorage.AdvertFeeFloor("https://storage.invalid"); price <= floor || price != 410 {
		t.Fatalf("quote = %d, want 410 (4096 B for a month at %d sats/GB-month), above the floor %d", price, paidStorageRate, floor)
	}
	client := payingClient(t, brc105BuiltValid)
	result, err := stockStorageUploader(t, f, client).PublishFile(context.Background(),
		sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil || !result.Published || result.UhrpURL != storageTestURL(t, data) {
		t.Fatalf("PublishFile = %+v, %v", result, err)
	}
	if paid := f.wallet.internalized(); len(paid) != 1 || paid[0] != uint64(price) {
		t.Fatalf("node wallet internalized %v, want one payment of %d", paid, price)
	}
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].Size != int64(len(data)) {
		t.Fatalf("stored objects = %+v, %v", objects, err)
	}
	if !bytes.Equal(cdnBytes(t, f, objects[0].ID, result.UhrpURL), data) {
		t.Fatal("/cdn served different bytes")
	}
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{
		Facilitator: storageEngineFacilitator{eng: f.eng}, NetworkPreset: overlay.NetworkMainnet,
		HostOverrides: map[string][]string{topics.UHRPLookupServiceName: {"https://storage.invalid"}},
	})
	downloader := sdkstorage.NewStorageDownloader(sdkstorage.DownloaderConfig{Network: overlay.NetworkMainnet},
		sdkstorage.WithLookupResolver(resolver), sdkstorage.WithDownloaderClient(f.client))
	download, err := downloader.Download(context.Background(), result.UhrpURL)
	if err != nil || !bytes.Equal(download.Data, data) {
		t.Fatalf("stock download = %d bytes, %v", len(download.Data), err)
	}
}

// A BRC-105 payment one satoshi short is refused by the gate before any
// wallet action: nothing is internalized, no advert is minted and no space
// is reserved. A payment buys one attempt, so nothing is refunded either.
func TestStorageUnderpaymentRefusedBeforeWalletAction(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	client := payingClient(t, brc105BuiltUnderpaid)
	status, answer := storageAuthFetch(t, f, client, http.MethodPost, "/upload", map[string]any{"fileSize": 4096, "retentionPeriod": 43200})
	if status != http.StatusBadRequest || answer["code"] != "ERR_PAYMENT_FAILED" {
		t.Fatalf("underpaid upload = %d %#v, want 400 ERR_PAYMENT_FAILED", status, answer)
	}
	if paid := f.wallet.internalized(); len(paid) != 0 || f.wallet.createCalls.Load() != 0 {
		t.Fatalf("node wallet internalized %v, created %d actions; want none", paid, f.wallet.createCalls.Load())
	}
	if st := f.store.Status(); st.Reserved != 0 || st.FileCount != 0 {
		t.Fatalf("underpayment left storage state %+v", st)
	}
	_, err := stockStorageUploader(t, f, client).PublishFile(context.Background(),
		sdkstorage.UploadableFile{Data: randomBytes(t, 4096), Type: "application/octet-stream"}, 43200)
	if err == nil {
		t.Fatal("the stock uploader published with an underpayment")
	}
}

// An unpaid customer request is a 402 carrying the BRC-105 challenge for the
// quoted price; the operator is served the same request free.
func TestStorageUploadChallengeNamesTheQuotedPrice(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	price := quotedPrice(t, f, 4096, 43200)
	_, _, customer := newKeyWallet(t)
	capture := &brc105CaptureTransport{base: f.client.Transport}
	response, err := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging()).Fetch(
		context.Background(), "https://storage.invalid/upload", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"},
			Body: []byte(`{"fileSize":4096,"retentionPeriod":43200}`),
		})
	if err == nil {
		response.Body.Close()
	}
	challenge := capture.challenge()
	if challenge.Get(headerBRC105Sats) != strconv.FormatInt(price, 10) || challenge.Get(headerBRC105Prefix) == "" {
		t.Fatalf("402 challenge = %v, want %d satoshis required with a derivation prefix", challenge, price)
	}
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{"fileSize": 4096, "retentionPeriod": 43200})
	if status != http.StatusOK || issued["amount"] != float64(0) {
		t.Fatalf("operator upload = %d %#v, want 200 at no charge", status, issued)
	}
	if paid := f.wallet.internalized(); len(paid) != 0 {
		t.Fatalf("operator upload internalized %v", paid)
	}
}

// A customer renewal through the stock client pays the file's size times the
// added minutes and extends both the expiry and the advert; the node is paid
// once for the upload and once for the renewal.
func TestStockRenewChargesSizeTimesMinutesAndExtendsAdvert(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	data := randomBytes(t, 4096)
	client := payingClient(t, brc105BuiltValid)
	up := stockStorageUploader(t, f, client)
	published, err := up.PublishFile(context.Background(), sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil {
		t.Fatal(err)
	}
	objects, _, _ := f.store.List("", false, 10)
	if len(objects) != 1 {
		t.Fatalf("stored objects = %+v", objects)
	}
	before := objects[0]
	renewPrice := quotedPrice(t, f, int64(len(data)), 86400)
	renewed, err := up.RenewFile(context.Background(), published.UhrpURL, 86400)
	if err != nil || renewed.Status != "success" || renewed.Amount != renewPrice ||
		renewed.PrevExpiryTime != before.Expiry || renewed.NewExpiryTime != before.Expiry+86400*60 {
		t.Fatalf("RenewFile = %+v, %v; want amount %d, %d -> %d", renewed, err, renewPrice, before.Expiry, before.Expiry+86400*60)
	}
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || after.Expiry != renewed.NewExpiryTime || after.AdvertOutpoint == before.AdvertOutpoint || after.AdvertOutpoint == "" {
		t.Fatalf("renewed object = %+v, %v (before %+v)", after, err, before)
	}
	paid := f.wallet.internalized()
	if len(paid) != 2 || paid[1] != uint64(renewPrice) {
		t.Fatalf("node wallet internalized %v, want the upload then %d", paid, renewPrice)
	}
}

// With the price at 0 (the operator's subsidy) a customer upload is served
// without a 402: the stock uploader pays nothing, the node pays the advert,
// and the BRC-31 identity on the request is still recorded as the uploader.
func TestStoragePriceZeroServesWithoutPayment(t *testing.T) {
	f := newPaidStorageFixture(t, 0)
	data := randomBytes(t, 4096)
	if price := quotedPrice(t, f, int64(len(data)), 43200); price != 0 {
		t.Fatalf("subsidized quote = %d", price)
	}
	_, keyHex, base := newKeyWallet(t)
	client := refusingClient{Interface: base, t: t}
	result, err := stockStorageUploader(t, f, client).PublishFile(context.Background(),
		sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil || !result.Published {
		t.Fatalf("subsidized PublishFile = %+v, %v", result, err)
	}
	if paid := f.wallet.internalized(); len(paid) != 0 {
		t.Fatalf("subsidized upload internalized %v", paid)
	}
	objects, _, _ := f.store.List("", false, 10)
	if len(objects) != 1 || objects[0].Uploader != keyHex || objects[0].AdvertOutpoint == "" {
		t.Fatalf("stored objects = %+v, want one by %s with an advert", objects, keyHex)
	}
	if !bytes.Equal(cdnBytes(t, f, objects[0].ID, result.UhrpURL), data) {
		t.Fatal("/cdn served different bytes")
	}
}

// The operator is never charged on a storage route, whatever the price: the
// operator identity over BRC-31 uploads and renews free with no 402 and no
// payment, and the admin token's upload route is free too. The customer
// price at this rate is the whole supply's worth, so a charge would show.
func TestOperatorNeverChargedOnStorageRoutes(t *testing.T) {
	f := newPaidStorageFixture(t, 2_100_000_000_000_000)
	f.srv.authToken = "token"
	data := randomBytes(t, 4096)
	if price := quotedPrice(t, f, int64(len(data)), 43200); price <= 1_000_000_000 {
		t.Fatalf("customer quote = %d, want a price that would show", price)
	}
	capture := &brc105CaptureTransport{base: f.client.Transport}
	operatorFetch := authhttp.New(f.operator, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	up, err := sdkstorage.NewUploader(sdkstorage.UploaderConfig{StorageURL: "https://storage.invalid", Wallet: f.operator},
		sdkstorage.WithAuthFetcher(operatorFetch), sdkstorage.WithUploaderClient(f.client))
	if err != nil {
		t.Fatal(err)
	}
	published, err := up.PublishFile(context.Background(), sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil || !published.Published {
		t.Fatalf("operator PublishFile = %+v, %v", published, err)
	}
	renewed, err := up.RenewFile(context.Background(), published.UhrpURL, 43200)
	if err != nil || renewed.Status != "success" || renewed.Amount != 0 || renewed.NewExpiryTime != renewed.PrevExpiryTime+43200*60 {
		t.Fatalf("operator RenewFile = %+v, %v", renewed, err)
	}
	if len(capture.challenge()) != 0 || capture.payment() != "" || len(f.wallet.internalized()) != 0 {
		t.Fatalf("operator saw a challenge %v, paid %q, internalized %v", capture.challenge(), capture.payment(), f.wallet.internalized())
	}
	tokenData := randomBytes(t, 4096)
	tokenHash := sha256.Sum256(tokenData)
	token := tokenAdminRequest(f.srv, http.MethodPost, "/admin/storage/upload", "token",
		`{"fileSize":4096,"retentionPeriod":43200,"sha256":"`+hex.EncodeToString(tokenHash[:])+`"}`)
	var issued struct {
		Status    string `json:"status"`
		Amount    *int64 `json:"amount"`
		UploadURL string `json:"uploadURL"`
	}
	if err := decodeLoose(token.Body.Bytes(), &issued); token.Code != http.StatusOK || err != nil || issued.Amount == nil || *issued.Amount != 0 || issued.UploadURL == "" {
		t.Fatalf("token upload = %d %s (%v)", token.Code, token.Body.String(), err)
	}
	if put := storageDirectPut(t, f, issued.UploadURL, tokenData); put.Code != http.StatusOK {
		t.Fatalf("token-issued PUT = %d %s", put.Code, put.Body.String())
	}
	if paid := f.wallet.internalized(); len(paid) != 0 {
		t.Fatalf("operator routes internalized %v", paid)
	}
}

func decodeLoose(raw []byte, into any) error { return json.Unmarshal(raw, into) }
