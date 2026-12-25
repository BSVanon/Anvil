package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/spv"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// headerGoldenFile holds header-payment exchanges captured on 84708827, the
// base of the multipart rollout. Regenerate on that tree only:
//
//	ANVIL_UPDATE_HEADER_GOLDEN=1 go test ./internal/api -run TestHeaderPaymentsMatchBase
const headerGoldenFile = "testdata/header_payment_golden_84708827.json"

type goldenExchange struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type goldenRoute struct {
	Exchanges []goldenExchange `json:"exchanges"`
	// Insertions counts the payments the node wallet internalized; on
	// queue-paid it counts the messages delivered to the queue instead
	// (goldenPaidQueue), since that route's toll is not a node payment.
	Insertions int `json:"insertions"`
	Recovery   int `json:"recoveryFiles"`
	Results    int `json:"resultFiles"`
}

// goldenVolatile names every value the comparison masks, each replaced by a
// placeholder that names it, so fixed keys, codes, messages and amounts stay
// literal. Each is fresh per run: a key derived for this payment, a txid of a
// transaction built with fresh keys, an identity key the fixture generates, a
// time or interval read from the clock, or a storage token derived from them.
var goldenVolatile = []struct {
	pattern *regexp.Regexp
	replace string
}{
	// JSON string or number values at these keys: the per-payment payee
	// script, txids, message IDs, the node's identity key, expiry times and
	// the header sync lag.
	{regexp.MustCompile(`"(payee_locking_script_hex|txid|messageId|identity_key|newExpiryTime|prevExpiryTime|sync_lag_secs)":("[^"]*"|\d+)`), `"$1":"<$1>"`},
	// The sync lag quoted in the stale-headers warning.
	{regexp.MustCompile(`sync lag \d+s`), `sync lag <secs>s`},
	// The upload URL's object ID, uploader identity, the HMAC over them, and
	// its expiry, which follows the storage fixture's wall clock.
	{regexp.MustCompile(`(\?|&|\\u0026)(hmac|objectID|uploader|expiry)=[^&"\\]*`), `${1}${2}=<${2}>`},
}

// goldenVolatileHeaders are the response headers whose values are masked: the
// derivation prefix is a fresh nonce for every challenge.
var goldenVolatileHeaders = map[string]bool{"X-Bsv-Payment-Derivation-Prefix": true}

// goldenDroppedHeader reports a response header the comparison leaves out:
// the BRC-31 response headers (x-bsv-auth-*: the session nonces, the node's
// fresh identity key, the request ID and the signature over the response,
// which the client itself verifies), Date (the clock) and Content-Length
// (the body's length, which the masked values change; the body itself is
// compared).
func goldenDroppedHeader(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "x-bsv-auth-") || name == "Date" || name == "Content-Length"
}

func goldenNormalize(value string) string {
	for _, v := range goldenVolatile {
		value = v.pattern.ReplaceAllString(value, v.replace)
	}
	return value
}

// goldenCapture records every answer on one route path.
type goldenCapture struct {
	base http.RoundTripper
	path string
	mu   sync.Mutex
	seen []goldenExchange
	raw  string
}

func (c *goldenCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || r.URL.Path != c.path {
		return resp, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	exchange := goldenExchange{Status: resp.StatusCode, Headers: map[string]string{}, Body: goldenNormalize(string(body))}
	for name, values := range resp.Header {
		if goldenDroppedHeader(name) {
			continue
		}
		value := strings.Join(values, "|")
		if goldenVolatileHeaders[name] {
			value = "<" + name + ">"
		}
		exchange.Headers[name] = value
	}
	c.mu.Lock()
	c.seen = append(c.seen, exchange)
	c.raw = string(body)
	c.mu.Unlock()
	return resp, nil
}

func goldenFileCount(t *testing.T, dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1
	}
	n := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			n++
		}
	}
	return n
}

type goldenNode struct {
	f       *storageUploadFixture
	results map[string]goldenRoute
	lastRaw string
}

func (g *goldenNode) pay(t *testing.T, name string, caller *brc105BuildingWallet, method, path, contentType string, body []byte) {
	t.Helper()
	capture := &goldenCapture{base: g.f.client.Transport, path: path}
	client := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	headers := map[string]string{}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	before := len(g.f.wallet.internalized())
	resp, err := client.Fetch(t.Context(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{Method: method, Headers: headers, Body: body})
	require.NoError(t, err, name)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	g.lastRaw = capture.raw
	g.results[name] = goldenRoute{
		Exchanges: capture.seen, Insertions: len(g.f.wallet.internalized()) - before,
		Recovery: goldenFileCount(t, g.f.srv.paymentGate.brc105.recovery.dir), Results: goldenFileCount(t, g.f.srv.paidResults.dir),
	}
}

// Header payments answer as on 84708827, response and side effects alike, in
// the twelve cases exercised here: POST /upload and /renew, /broadcast with a
// raw and a JSON body, POST /data, the paid GET /status and /headers/tip,
// /relay/q free and paid, a fixed-price and a side-car-priced side-car, and
// POST /q/{id} on a paid queue. Every fixed key, code, message, amount and
// header is compared literally; only the values goldenVolatile and
// goldenVolatileHeaders name are masked, and only the headers
// goldenDroppedHeader names are left out. The other paid routes (the other
// paid GET reads) are not exercised here. The only difference allowed is the
// offer's transport advertisement on the two routes this step opts in.
func TestHeaderPaymentsMatchBase(t *testing.T) {
	g := &goldenNode{results: map[string]goldenRoute{}}
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })
	proofs, err := spv.NewProofStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = proofs.Close() })
	envelopes, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = envelopes.Close() })
	g.f = newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.HeaderStore, c.ProofStore, c.EnvelopeStore, c.Validator = hs, proofs, envelopes, spv.NewValidator(hs)
		c.EndpointPrices["/broadcast"], c.EndpointPrices["/data"], c.EndpointPrices["/status"], c.EndpointPrices["/relay/q"] = 10, 10, 5, 7
		c.EndpointPrices["/headers/tip"] = 3
	})
	g.f.srv.SetRelay(relay.New(relay.Options{
		PriceSats: 7, MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 3, MaxInFlight: 4,
		FreePerAddressPerHour: 10, FreePerIdentityPerHour: 1, FreeNodePerHour: 10, PerHostPerMinute: 10,
	}))
	g.f.srv.SetRelayAccess("open", nil)
	newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))

	customer := payingClient(t, brc105BuiltValid)
	data := []byte("golden upload")
	g.pay(t, "upload", customer, http.MethodPost, "/upload", "application/json", []byte(fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60}`, len(data))))
	link, _ := resultUploadLink(t, storageResultReply{status: http.StatusOK, body: g.lastRaw})
	require.Equal(t, http.StatusOK, storageDirectPut(t, g.f, link, data).Code)
	g.pay(t, "renew", customer, http.MethodPost, "/renew", "application/json",
		[]byte(fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))))
	beef := buildValidBEEF(t)
	g.pay(t, "broadcast-raw", customer, http.MethodPost, "/broadcast", "application/octet-stream", beef)
	g.pay(t, "broadcast-json", customer, http.MethodPost, "/broadcast", "application/json", []byte(fmt.Sprintf(`{"beef":"%x"}`, beef)))
	seed := sha256.Sum256([]byte("golden envelope test key")) // a fixed test key: the stored key names it
	key, _ := ec.PrivateKeyFromBytes(seed[:])
	env := &envelope.Envelope{Type: "data", Topic: "golden:header", Payload: `{"golden":true}`, Durable: true, Timestamp: 1766448000}
	env.Sign(key)
	signed, err := env.Marshal()
	require.NoError(t, err)
	g.pay(t, "data", customer, http.MethodPost, "/data", "application/json", signed)
	g.pay(t, "status", customer, http.MethodGet, "/status", "", nil)
	g.pay(t, "headers-tip", customer, http.MethodGet, "/headers/tip", "", nil)
	relayBody, _ := json.Marshal(relayRequest{To: relayTestDestination, ContentType: "text/plain", Body: base64.StdEncoding.EncodeToString([]byte("x"))})
	g.pay(t, "relay-free", customer, http.MethodPost, "/relay/q", "application/json", relayBody)
	g.pay(t, "relay-paid", customer, http.MethodPost, "/relay/q", "application/json", relayBody)

	for _, kind := range []struct {
		name      string
		configure func(*sidecar.Entry)
		reply     func(http.ResponseWriter, sidecarCall)
	}{
		{"sidecar-fixed", func(e *sidecar.Entry) { e.PriceSats = 410 }, nil},
		{"sidecar-dynamic", dynamicPricing(100), quoting("50")},
	} {
		sf := newPaidSidecarFixture(t, kind.configure, kind.reply)
		node := &goldenNode{f: sf.storageUploadFixture, results: g.results}
		node.pay(t, kind.name, payingClient(t, brc105BuiltValid), http.MethodPost, "/svc/x/a", "text/plain", []byte("golden"))
	}

	g.results["queue-paid"] = goldenPaidQueue(t)

	if os.Getenv("ANVIL_UPDATE_HEADER_GOLDEN") != "" {
		raw, err := json.MarshalIndent(g.results, "", " ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(headerGoldenFile, append(raw, '\n'), 0o644))
		return
	}
	raw, err := os.ReadFile(headerGoldenFile)
	require.NoError(t, err)
	var want map[string]goldenRoute
	require.NoError(t, json.Unmarshal(raw, &want))
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	require.Len(t, g.results, len(want))
	for _, name := range names {
		got := g.results[name]
		if name == "data" || strings.HasPrefix(name, "broadcast") {
			for i := range got.Exchanges {
				exchange := &got.Exchanges[i]
				if exchange.Status != http.StatusPaymentRequired {
					continue
				}
				require.Equal(t, "header, multipart", exchange.Headers["X-Bsv-Payment-Transports"], name)
				delete(exchange.Headers, "X-Bsv-Payment-Transports")
				exchange.Headers["Access-Control-Expose-Headers"] = strings.TrimSuffix(exchange.Headers["Access-Control-Expose-Headers"], ", "+headerBRC105Transports)
			}
		}
		require.Equal(t, want[name], got, name)
	}
}
