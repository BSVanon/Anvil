package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/spv"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

type channelRouteChain struct{ height uint32 }

func init() {
	unclassifiedAllowed["channel_routes.go|\"/.well-known/bsv-channel/v1/status/\""] = "BRC-31 authenticated payer status, not payment"
}

func (c channelRouteChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}
func (c channelRouteChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

type channelRouteProofs struct{}

func (channelRouteProofs) FetchBEEF(string) ([]byte, string, error) { return nil, "", nil }
func (channelRouteProofs) TxStatus(string) (*spv.TxStatusResult, error) {
	return &spv.TxStatusResult{}, nil
}

func channelRouteServer(t *testing.T) (*Server, string, *authhttp.AuthFetch, *authhttp.AuthFetch) {
	t.Helper()
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	_, payerIdentity, payerWallet := newKeyWallet(t)
	_, _, otherWallet := newKeyWallet(t)
	store, err := channels.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service, err := channels.NewService(t.Context(), channels.Config{
		Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100, MinFeeSatoshis: 10,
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
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity, Channels: service})
	httpClient := newPipeHTTPClient(t, srv.Handler())
	return srv, channelID,
		authhttp.New(payerWallet, authhttp.WithHttpClient(httpClient)),
		authhttp.New(otherWallet, authhttp.WithHttpClient(httpClient))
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

func TestChannelStatusIsVisibleOnlyToAuthenticatedPayer(t *testing.T) {
	_, channelID, payer, other := channelRouteServer(t)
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
	srv, channelID, _, _ := channelRouteServer(t)
	for _, test := range []struct{ path, method string }{
		{"/.well-known/bsv-channel/v1/terms", http.MethodGet},
		{"/.well-known/bsv-channel/v1/open", http.MethodPost},
		{"/.well-known/bsv-channel/v1/fund", http.MethodPost},
		{"/.well-known/bsv-channel/v1/reissue", http.MethodPost},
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
	srv, _, _, _ := channelRouteServer(t)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/.well-known/bsv-channel/v1/terms", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"minLock":26`) || !strings.Contains(recorder.Body.String(), `"minFee":10`) {
		t.Fatalf("terms = %d %s", recorder.Code, recorder.Body.String())
	}
	bad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bad, httptest.NewRequest(http.MethodPost, "/.well-known/bsv-channel/v1/fund", strings.NewReader(`{"channelId":"x","depositBeef":"!"}`)))
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), `"error":"malformed"`) {
		t.Fatalf("malformed = %d %s", bad.Code, bad.Body.String())
	}
}
