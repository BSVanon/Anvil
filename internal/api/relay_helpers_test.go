package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/relay"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const relayTestID = "0123456789abcdef0123456789abcdef"

var relayTestDestination = "https://relay-target.example/q/" + relayTestID

// relayStub is the destination: it records the requests the relay sends and
// answers with reply.
type relayStub struct {
	mu    sync.Mutex
	calls []*http.Request
	reply func(*http.Request) (*http.Response, error)
}

func (s *relayStub) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	s.mu.Unlock()
	return s.reply(req)
}

func (s *relayStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func relayReply(status int, header http.Header, body string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func newRelayStub(t *testing.T, reply func(*http.Request) (*http.Response, error)) *relayStub {
	t.Helper()
	stub := &relayStub{reply: reply}
	netguard.SetRoundTripperForTest(t, stub)
	return stub
}

// newRelayServer is a BRC-31 test server with the owner relay on.
func newRelayServer(t *testing.T, opts relay.Options, policy ...func(*messaging.Store, string) MessagingPolicy) (*Server, *httptest.Server) {
	t.Helper()
	srv, _ := buildTestServerBRC31(t, nil, policy...)
	if opts.MaxBodyBytes == 0 {
		opts.MaxBodyBytes = 1 << 20
	}
	if opts.PerOwnerPerMinute == 0 {
		opts.PerOwnerPerMinute = 60
	}
	srv.SetRelay(relay.New(opts))
	srv.SetRelayAccess("open", nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// relayResult is what a client of POST /relay/q gets: the HTTP status, the
// response headers on the wire and the body. When the status is 200 the body
// is the envelope.
type relayResult struct {
	code   int
	header http.Header
	body   []byte
}

// wireHeaderCapture records the response headers the relay route put on the
// wire; the reference client keeps only x-bsv-* of them.
// wireHeaderCapture keeps the /relay/q answer's wire headers. A non-empty
// forwardedFor is set as X-Forwarded-For on every request, the way a trusted
// proxy would; AuthFetch itself refuses to send that header.
type wireHeaderCapture struct {
	wire         *http.Header
	forwardedFor string
}

func (c wireHeaderCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.forwardedFor != "" {
		req = req.Clone(req.Context())
		req.Header.Set("X-Forwarded-For", c.forwardedFor)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && req.URL.Path == "/relay/q" {
		*c.wire = resp.Header.Clone()
	}
	return resp, err
}

// authRelayJSON posts the JSON request to /relay/q as owner over BRC-31, the
// way the reference client does: only content-type is sent besides the BRC-31
// headers.
func authRelayJSON(t *testing.T, owner sdkwallet.Interface, base string, request any) relayResult {
	return authRelayJSONHeaders(t, owner, base, request, nil)
}

// authRelayJSONHeaders adds trusted-proxy headers to a BRC-31 relay request.
func authRelayJSONHeaders(t *testing.T, owner sdkwallet.Interface, base string, request any, headers map[string]string) relayResult {
	t.Helper()
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var wire http.Header
	client := authhttp.New(owner, authhttp.WithHttpClientTransport(wireHeaderCapture{wire: &wire, forwardedFor: headers["X-Forwarded-For"]}))
	requestHeaders := map[string]string{"Content-Type": "application/json"}
	for name, value := range headers {
		if name != "X-Forwarded-For" {
			requestHeaders[name] = value
		}
	}
	resp, err := client.Fetch(context.Background(), base+"/relay/q", &authhttp.SimplifiedFetchRequestOptions{
		Method: "POST", Headers: requestHeaders, Body: payload,
	})
	if err != nil {
		t.Fatalf("AuthFetch /relay/q: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return relayResult{code: resp.StatusCode, header: wire, body: raw}
}

// authRelay relays body (as text/plain) to destination with the named
// pass-through headers.
func authRelay(t *testing.T, owner sdkwallet.Interface, base, destination, body string, headers map[string]string) relayResult {
	t.Helper()
	return authRelayJSON(t, owner, base, map[string]any{
		"to": destination, "contentType": "text/plain",
		"body": base64.StdEncoding.EncodeToString([]byte(body)), "headers": headers,
	})
}

func authRelayFrom(t *testing.T, owner sdkwallet.Interface, base, address, destination string) relayResult {
	t.Helper()
	return authRelayJSONHeaders(t, owner, base, map[string]any{
		"to": destination, "contentType": "text/plain",
		"body": base64.StdEncoding.EncodeToString([]byte("x")),
	}, map[string]string{"X-Forwarded-For": address})
}

// relayEnvelope is the decoded 200 answer.
type relayEnvelope struct {
	Status      int               `json:"status"`
	ContentType string            `json:"contentType"`
	Body        string            `json:"body"`
	Headers     map[string]string `json:"headers"`
}

// envelope decodes a 200 answer and its base64 body.
func (a relayResult) envelope(t *testing.T) (relayEnvelope, string) {
	t.Helper()
	var env relayEnvelope
	if a.code != http.StatusOK || json.Unmarshal(a.body, &env) != nil {
		t.Fatalf("answer = %d %s, want the 200 envelope", a.code, a.body)
	}
	decoded, err := base64.StdEncoding.DecodeString(env.Body)
	if err != nil {
		t.Fatalf("envelope body is not base64: %v", err)
	}
	return env, string(decoded)
}

func (a relayResult) codeIs(t *testing.T, status int, code string) {
	t.Helper()
	if a.code != status || !strings.Contains(string(a.body), `"code":"`+code+`"`) {
		t.Fatalf("answer = %d %s, want %d %s", a.code, a.body, status, code)
	}
}
