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

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/spv"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

type channelRouteChain struct{ height uint32 }

func (c channelRouteChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}
func (c channelRouteChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

type channelRouteProofs struct{}

func (channelRouteProofs) FetchBEEF(string) ([]byte, string, error) { return nil, "", nil }
func (channelRouteProofs) TxStatus(string) (*spv.TxStatusResult, error) {
	return &spv.TxStatusResult{}, nil
}

type channelWireCaptureTransport struct {
	mu      sync.Mutex
	handler http.Handler
	status  int
	body    string
}

func (t *channelWireCaptureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	if response.StatusCode == http.StatusPaymentRequired {
		t.mu.Lock()
		t.status, t.body = response.StatusCode, recorder.Body.String()
		t.mu.Unlock()
	}
	return response, nil
}

func (t *channelWireCaptureTransport) captured() (int, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status, t.body
}

func channelRouteServer(t *testing.T) (*Server, string, string, *authhttp.AuthFetch, *authhttp.AuthFetch, *channelWireCaptureTransport) {
	t.Helper()
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	_, payerIdentity, payerWallet := newKeyWallet(t)
	_, _, otherWallet := newKeyWallet(t)
	store, err := channels.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service, err := channels.NewService(t.Context(), channels.Config{
		Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100, MinFeeSatoshis: 10, MaxBEEFBytes: 1,
	}, store, nodeWallet, channelRouteChain{height: 100}, channelRouteProofs{})
	if err != nil {
		t.Fatal(err)
	}
	channelID := strings.Repeat("41", 32)
	if _, err := service.Open(t.Context(), channels.OpenRequest{
		ChannelID: channelID, PayerIdentityKey: payerIdentity, DepositTxID: strings.Repeat("42", 32),
		DepositValue: 1000, RefundLockTime: 150, Fee: 10,
	}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
	srv.SetChannels(service)
	transport := &channelWireCaptureTransport{handler: srv.Handler()}
	return srv, channelID, payerIdentity,
		authhttp.New(payerWallet, authhttp.WithHttpClientTransport(transport)),
		authhttp.New(otherWallet, authhttp.WithHttpClientTransport(transport)), transport
}

func fetchChannelStatus(t *testing.T, client *authhttp.AuthFetch, channelID string) (int, string) {
	t.Helper()
	response, err := client.Fetch(t.Context(), "http://node.test/.well-known/bsv-channel/v1/status/"+channelID, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(raw)
}

func fetchChannelJSON(t *testing.T, client *authhttp.AuthFetch, path string, body any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Fetch(t.Context(), "http://node.test"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(responseBody)
}

func sendChannelJSON(client *authhttp.AuthFetch, path string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	response, err := client.Fetch(context.Background(), "http://node.test"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: raw,
	})
	if response != nil {
		_ = response.Body.Close()
	}
	return err
}

func TestChannelStatusIsVisibleOnlyToAuthenticatedPayer(t *testing.T) {
	_, channelID, _, payer, other, _ := channelRouteServer(t)
	status, body := fetchChannelStatus(t, payer, channelID)
	if status != http.StatusOK {
		t.Fatalf("payer status = %d %s", status, body)
	}
	var got channels.Status
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.State != channels.StateOpened || got.LockHeight != 150 {
		t.Fatalf("status body = %s, %v", body, err)
	}
	otherStatus, otherBody := fetchChannelStatus(t, other, channelID)
	unknownStatus, unknownBody := fetchChannelStatus(t, payer, strings.Repeat("ff", 32))
	if otherStatus != http.StatusNotFound || otherStatus != unknownStatus || otherBody != unknownBody || !strings.Contains(otherBody, `"error":"unknown-channel"`) {
		t.Fatalf("owner leak: other=(%d,%q) unknown=(%d,%q)", otherStatus, otherBody, unknownStatus, unknownBody)
	}
}

func TestChannelPublicRoutesAndStatusAnswerPreflight(t *testing.T) {
	srv, channelID, _, _, _, _ := channelRouteServer(t)
	for _, test := range []struct{ path, method string }{
		{"/.well-known/bsv-channel/v1/terms", http.MethodGet},
		{"/.well-known/bsv-channel/v1/open", http.MethodPost},
		{"/.well-known/bsv-channel/v1/fund", http.MethodPost},
		{"/.well-known/bsv-channel/v1/reissue", http.MethodPost},
		{"/.well-known/bsv-channel/v1/close", http.MethodPost},
		{"/.well-known/bsv-channel/v1/status/" + channelID, http.MethodGet},
	} {
		req := httptest.NewRequest(http.MethodOptions, test.path, nil)
		req.Header.Set("Access-Control-Request-Method", test.method)
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, req)
		if recorder.Code != http.StatusNoContent || recorder.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s preflight = %d, headers %v", test.path, recorder.Code, recorder.Header())
		}
	}
}

func TestChannelTermsAndMalformedWireResponses(t *testing.T) {
	srv, channelID, _, payer, _, _ := channelRouteServer(t)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/.well-known/bsv-channel/v1/terms", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"minLock":26`) || !strings.Contains(recorder.Body.String(), `"minFee":10`) {
		t.Fatalf("terms = %d %s", recorder.Code, recorder.Body.String())
	}
	badStatus, badBody := fetchChannelJSON(t, payer, "/.well-known/bsv-channel/v1/fund", channelFundRequest{ChannelID: channelID, DepositBEEF: "!"})
	if badStatus != http.StatusBadRequest || !strings.Contains(badBody, `"error":"malformed"`) {
		t.Fatalf("malformed = %d %s", badStatus, badBody)
	}
}

func TestChannelAdmissionRoutesRequireMatchingBRC31Payer(t *testing.T) {
	srv, existingID, payerIdentity, payer, other, _ := channelRouteServer(t)
	request := channels.OpenRequest{
		ChannelID: strings.Repeat("43", 32), PayerIdentityKey: payerIdentity,
		DepositTxID: strings.Repeat("44", 32), DepositValue: 1000, RefundLockTime: 150, Fee: 10,
	}
	status, _ := fetchChannelJSON(t, other, "/.well-known/bsv-channel/v1/open", request)
	if status == http.StatusOK {
		t.Fatal("different authenticated payer opened channel")
	}
	status, body := fetchChannelJSON(t, payer, "/.well-known/bsv-channel/v1/open", request)
	if status != http.StatusOK || !strings.Contains(body, request.ChannelID) {
		t.Fatalf("payer open = %d %s", status, body)
	}
	tooLarge, body := fetchChannelJSON(t, payer, "/.well-known/bsv-channel/v1/fund", channelFundRequest{ChannelID: existingID, DepositBEEF: "AAAA"})
	if tooLarge != http.StatusRequestEntityTooLarge || !strings.Contains(body, channels.CodeTooLarge) {
		t.Fatalf("oversize fund = %d %s", tooLarge, body)
	}

	raw, _ := json.Marshal(request)
	unauthenticated := httptest.NewRecorder()
	httpRequest := httptest.NewRequest(http.MethodPost, "/.well-known/bsv-channel/v1/open", strings.NewReader(string(raw)))
	httpRequest.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(unauthenticated, httpRequest)
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated open = %d %s", unauthenticated.Code, unauthenticated.Body.String())
	}
}

func TestChannelUnavailableErrorAnswers503(t *testing.T) {
	recorder := httptest.NewRecorder()
	new(Server).writeChannelError(recorder, &channels.Error{Code: channels.CodeUnavailable})
	if recorder.Code != http.StatusServiceUnavailable || recorder.Body.String() != "{\"error\":\"temporarily-unavailable\"}\n" {
		t.Fatalf("unavailable = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestChannelFundAndReissueHideOwnerWithDraftUnknownStatus(t *testing.T) {
	_, existingID, _, payer, other, capture := channelRouteServer(t)
	unknownID := strings.Repeat("ff", 32)
	for _, test := range []struct {
		name string
		path string
		body func(string) any
	}{
		{"fund", "/.well-known/bsv-channel/v1/fund", func(id string) any {
			return channelFundRequest{ChannelID: id, DepositBEEF: "AA=="}
		}},
		{"reissue", "/.well-known/bsv-channel/v1/reissue", func(id string) any {
			return channelReissueRequest{ChannelID: id, DepositBEEF: "AA=="}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := sendChannelJSON(other, test.path, test.body(existingID)); err == nil {
				t.Fatal("wrong-owner 402 was not returned to the authenticated client")
			}
			wrongStatus, wrongBody := capture.captured()
			if err := sendChannelJSON(payer, test.path, test.body(unknownID)); err == nil {
				t.Fatal("unknown-channel 402 was not returned to the authenticated client")
			}
			unknownStatus, unknownBody := capture.captured()
			if wrongStatus != http.StatusPaymentRequired || wrongStatus != unknownStatus || wrongBody != unknownBody || wrongBody != "{\"error\":\"unknown-channel\"}\n" {
				t.Fatalf("wrong owner=(%d,%q), unknown=(%d,%q)", wrongStatus, wrongBody, unknownStatus, unknownBody)
			}
		})
	}
}

func TestChannelConfiguredBEEFCapBoundsPreAuthRead(t *testing.T) {
	const attackSize = int64(20 << 20)
	srv, _, _, _, _, _ := channelRouteServer(t)
	for _, path := range []string{
		"/.well-known/bsv-channel/v1/fund",
		"/.well-known/bsv-channel/v1/reissue",
	} {
		t.Run(path, func(t *testing.T) {
			reader := &brc31CountingReader{remaining: attackSize}
			request := httptest.NewRequest(http.MethodPost, path, reader)
			setUnsignedBRC31Headers(request)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, request)

			wantCap := int64(base64.StdEncoding.EncodedLen(1) + maxChannelJSONOverhead)
			spec := srv.channelBRC31BodyRoute(request, brc31JSONRoute(maxChannelJSONBody))
			if spec.route.MaxBody != wantCap {
				t.Fatalf("reservation body cap = %d, want %d", spec.route.MaxBody, wantCap)
			}
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
			if got, max := reader.read.Load(), wantCap+(64<<10); got > max {
				t.Fatalf("pre-auth read %d bytes, want at most %d", got, max)
			}
		})
	}
}
