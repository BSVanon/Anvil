package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/testlog"
	ohttp "github.com/chris-wood/ohttp-go"
)

func openTestOHTTP(t *testing.T, opts ohttpgateway.Options) *ohttpgateway.Gateway {
	t.Helper()
	if opts.Grace == 0 {
		opts.Grace = time.Hour
	}
	if opts.PerMinute == 0 {
		opts.PerMinute = 600
	}
	gateway, err := ohttpgateway.Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return gateway
}

func installTestOHTTP(t *testing.T, srv *Server, opts ohttpgateway.Options, requestLimit, responseLimit int) *ohttpgateway.Gateway {
	t.Helper()
	if srv.publicURL == "" {
		srv.publicURL = "https://node.invalid"
	}
	if requestLimit == 0 {
		requestLimit = 2 << 20
	}
	if responseLimit == 0 {
		responseLimit = 1 << 20
	}
	gateway := openTestOHTTP(t, opts)
	srv.SetOHTTP(gateway, requestLimit, responseLimit, 64, 10)
	return gateway
}

func newOHTTPTestRelay(t *testing.T, gatewayURL string) *httptest.Server {
	t.Helper()
	target, err := url.Parse(gatewayURL)
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(relay.Close)
	return relay
}

func ohttpPublicConfig(t *testing.T, base string) ohttp.PublicConfig {
	t.Helper()
	return ohttpPublicConfigWithClient(t, t.Context(), http.DefaultClient, base)
}

func logLeakOHTTPPublicConfig(t *testing.T, client *http.Client, base string, s *testlog.Sentinels) ohttp.PublicConfig {
	t.Helper()
	return ohttpPublicConfigWithClient(t, logLeakOuterResponseContext(t.Context(), t, s), client, base)
}

func ohttpPublicConfigWithClient(t *testing.T, ctx context.Context, client *http.Client, base string) ohttp.PublicConfig {
	t.Helper()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+ohttpGatewayPath, nil)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	observeLogLeakOuterResponse(ctx, response.Header)
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != ohttpKeysType || len(raw) < 2 {
		t.Fatalf("key config = %d %s %x", response.StatusCode, response.Header.Get("Content-Type"), raw)
	}
	n := int(raw[0])<<8 | int(raw[1])
	if n != len(raw)-2 {
		t.Fatalf("key config length = %d, body = %d", n, len(raw)-2)
	}
	config, err := ohttp.UnmarshalPublicConfig(raw[2:])
	if err != nil {
		t.Fatal(err)
	}
	return config
}

type logLeakOuterResponseKey struct{}

func watchLogLeakOuterResponse(t *testing.T, req *http.Request, s *testlog.Sentinels) {
	*req = *req.WithContext(logLeakOuterResponseContext(req.Context(), t, s))
}

func logLeakOuterResponseContext(ctx context.Context, t *testing.T, s *testlog.Sentinels) context.Context {
	observe := func(header http.Header) {
		t.Helper()
		testlog.Check(t, s.InHeaders(header))
	}
	return context.WithValue(ctx, logLeakOuterResponseKey{}, observe)
}

func observeLogLeakOuterResponse(ctx context.Context, header http.Header) {
	if observe, ok := ctx.Value(logLeakOuterResponseKey{}).(func(http.Header)); ok {
		observe(header)
	}
}

type preparedOHTTP struct {
	body    []byte
	context ohttp.EncapsulatedRequestContext
}

func prepareOHTTP(request *http.Request, client ohttp.Client) (preparedOHTTP, error) {
	// The pinned Binary HTTP encoder reads URL.Path as the full target.
	binary := request.Clone(request.Context())
	binary.URL.Path = request.URL.RequestURI()
	binary.URL.RawPath = ""
	binary.URL.RawQuery = ""
	binaryRequest := ohttp.BinaryRequest(*binary)
	raw, err := binaryRequest.Marshal()
	if err != nil {
		return preparedOHTTP{}, err
	}
	encapsulated, responseContext, err := client.EncapsulateRequest(raw)
	if err != nil {
		return preparedOHTTP{}, err
	}
	return preparedOHTTP{body: encapsulated.Marshal(), context: responseContext}, nil
}

func (p preparedOHTTP) post(ctx context.Context, gatewayURL string, outer *http.Client) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+ohttpGatewayPath, bytes.NewReader(p.body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", ohttpRequestType)
	response, err := outer.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	observeLogLeakOuterResponse(ctx, response.Header)
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != ohttpResponseType {
		return nil, fmt.Errorf("OHTTP gateway answered %d %s", response.StatusCode, raw)
	}
	encapsulated, err := ohttp.UnmarshalEncapsulatedResponse(raw)
	if err != nil {
		return nil, err
	}
	plain, err := p.context.DecapsulateResponse(encapsulated)
	if err != nil {
		return nil, err
	}
	response, err = ohttp.UnmarshalBinaryResponse(plain)
	if err != nil {
		return nil, err
	}
	response.Header = canonicalOHTTPResponseHeader(response.Header)
	return response, nil
}

func canonicalOHTTPResponseHeader(header http.Header) http.Header {
	canonical := make(http.Header, len(header))
	for name, values := range header {
		canonical[http.CanonicalHeaderKey(name)] = append(canonical[http.CanonicalHeaderKey(name)], values...)
	}
	return canonical
}

func TestMarshalOHTTPResponseJoinsRepeatedHeaderValues(t *testing.T) {
	raw, err := marshalOHTTPResponse(http.StatusOK, http.Header{"X-Response-Values": {"a", "b"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := ohttp.UnmarshalBinaryResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	response.Header = canonicalOHTTPResponseHeader(response.Header)
	if got := response.Header.Get("X-Response-Values"); got != "a, b" {
		t.Fatalf("repeated response header = %q, want %q", got, "a, b")
	}
	if len(response.Trailer) != 0 {
		t.Fatalf("response trailers = %v, want none", response.Trailer)
	}
}

type ohttpTestTransport struct {
	gatewayURL string
	client     ohttp.Client
	outer      *http.Client
}

func (t ohttpTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	prepared, err := prepareOHTTP(request, t.client)
	if err != nil {
		return nil, err
	}
	outer := t.outer
	if outer == nil {
		outer = http.DefaultClient
	}
	response, err := prepared.post(request.Context(), t.gatewayURL, outer)
	if response != nil {
		response.Request = request
	}
	return response, err
}

func ohttpJSON(t *testing.T, response *http.Response) map[string]any {
	t.Helper()
	defer response.Body.Close()
	var value map[string]any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func requireOHTTPCode(t *testing.T, response *http.Response, status int, code string) map[string]any {
	t.Helper()
	value := ohttpJSON(t, response)
	if response.StatusCode != status || value["code"] != code {
		t.Fatalf("inner response = %d %v, want %d %s", response.StatusCode, value, status, code)
	}
	return value
}
