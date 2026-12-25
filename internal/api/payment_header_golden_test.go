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
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/version"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// headerGoldenFile holds header-payment exchanges captured on 4851987d, the
// base of slice 7 step 2 (step 1 landed). Regenerate on that tree only, with
// this file copied in:
//
//	ANVIL_UPDATE_HEADER_GOLDEN=1 go test ./internal/api -run TestHeaderPaymentsMatchBase
const headerGoldenFile = "testdata/header_payment_golden_4851987d.json"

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
	// Calls are the requests the route sent on: the side-car's forwards (its
	// health probes left out) and the relay's sends to the destination.
	Calls []goldenCall `json:"calls,omitempty"`
}

// goldenCall is one request a route sent on, as its receiver saw it.
type goldenCall struct {
	Method  string            `json:"method"`
	Target  string            `json:"target"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// goldenCallOf records a forwarded request: its method, target, every
// header and the body, through goldenNormalize, with the values
// goldenVolatileCallHeaders names masked when present.
func goldenCallOf(method, target string, header http.Header, body []byte) goldenCall {
	call := goldenCall{Method: method, Target: target, Headers: map[string]string{}, Body: goldenNormalize(string(body))}
	for name, values := range header {
		value := goldenNormalize(strings.Join(values, "|"))
		if goldenVolatileCallHeaders[name] && value != "" {
			value = "<" + name + ">"
		}
		call.Headers[name] = value
	}
	return call
}

// goldenVolatileCallHeaders are the side-car forward headers fresh per run:
// the payer identity the fixture generates, the request ID, the HMAC over
// the forward, its wall-clock timestamp, and the txid of a payment built
// with fresh keys. Each is masked only when set, so an empty txid stays
// empty; payment acceptance and the satoshis paid are compared literally.
var goldenVolatileCallHeaders = map[string]bool{
	"X-Anvil-Sidecar-Identity-Key": true, "X-Anvil-Sidecar-Request-Id": true, "X-Anvil-Sidecar-Signature": true,
	"X-Anvil-Sidecar-Timestamp": true, "X-Anvil-Sidecar-Payment-Txid": true,
}

// goldenVolatile names every value the comparison masks, each replaced by a
// placeholder that names it, so fixed keys, codes, messages, amounts and the
// deterministic broadcast txids stay literal. Each masked value is fresh per
// run: a key derived for this payment, a message ID, an identity key the
// fixture generates, an interval read from the clock, or a storage token
// derived from them. A masked number stays a number (-1), a masked string a
// string. The storage expiry times are not masked: goldenClockRelative
// compares them exactly, as seconds from the fixture clock's start.
var goldenVolatile = []struct {
	pattern *regexp.Regexp
	replace string
}{
	// JSON string values at these keys: the per-payment payee script, message
	// IDs and the node's identity key.
	{regexp.MustCompile(`"(payee_locking_script_hex|messageId|identity_key)":"[^"]*"`), `"$1":"<$1>"`},
	// JSON number values at these keys: the header sync lag.
	{regexp.MustCompile(`"(sync_lag_secs)":-?\d+`), `"$1":-1`},
	// The node version, compared with the running build's: a release bump is
	// not a golden change, a wrong version is.
	{regexp.MustCompile(`"version":"` + regexp.QuoteMeta(version.Version) + `"`), `"version":"<version.Version>"`},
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

// goldenExpiryTime matches the storage expiry times in an answer.
var goldenExpiryTime = regexp.MustCompile(`"(newExpiryTime|prevExpiryTime)":(\d+)`)

// goldenClockRelative rewrites each storage expiry time as its offset in
// seconds from start, the fixture clock's time. That clock follows the wall
// clock (storageTestAnchor), so the absolute times differ between runs while
// the offsets (the retention and the renewal the requests ask for) do not.
// The value stays a number and is compared exactly.
func goldenClockRelative(value string, start int64) string {
	return goldenExpiryTime.ReplaceAllStringFunc(value, func(match string) string {
		parts := goldenExpiryTime.FindStringSubmatch(match)
		at, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return match
		}
		return fmt.Sprintf(`"%s":%d`, parts[1], at-start)
	})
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
	// start is the fixture clock's time, in Unix seconds.
	start int64
	mu    sync.Mutex
	seen  []goldenExchange
	raw   string
}

func (c *goldenCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || r.URL.Path != c.path {
		return resp, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	exchange := goldenExchange{Status: resp.StatusCode, Headers: map[string]string{}, Body: goldenClockRelative(goldenNormalize(string(body)), c.start)}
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
	capture := &goldenCapture{base: g.f.client.Transport, path: path, start: g.f.clock.Now().Unix()}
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

// Header payments answer as on 4851987d, response and side effects alike, in
// the twelve cases exercised here: POST /upload and /renew, /broadcast with a
// raw and a JSON body, POST /data, the paid GET /status and /headers/tip,
// /relay/q free and paid, a fixed-price and a side-car-priced side-car, and
// POST /q/{id} on a paid queue. Every fixed key, code, message, amount and
// header is compared literally; only the values goldenVolatile and
// goldenVolatileHeaders name are masked, and only the headers
// goldenDroppedHeader names are left out. The other paid routes (the other
// paid GET reads) are not exercised here. The only difference allowed is the
// offer's transport advertisement on the routes step 2 opts in: /relay/q, the
// paid queue and both side-car kinds.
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
	destination := newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))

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
	for _, name := range []string{"relay-free", "relay-paid"} {
		sent := destination.count()
		g.pay(t, name, customer, http.MethodPost, "/relay/q", "application/json", relayBody)
		route := g.results[name]
		destination.mu.Lock()
		for _, call := range destination.calls[sent:] {
			body, _ := io.ReadAll(call.Body)
			route.Calls = append(route.Calls, goldenCallOf(call.Method, call.URL.String(), call.Header, body))
		}
		destination.mu.Unlock()
		g.results[name] = route
	}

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
		route := g.results[kind.name]
		for _, call := range sf.stub.recorded() {
			if call.path != "/health" {
				route.Calls = append(route.Calls, goldenCallOf(call.method, call.path+"?"+call.query, call.header, call.body))
			}
		}
		g.results[kind.name] = route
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
		if name == "relay-paid" || name == "queue-paid" || strings.HasPrefix(name, "sidecar-") {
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
