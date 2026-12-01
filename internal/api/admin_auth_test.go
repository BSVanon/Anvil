package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func adminAuthFetch(t *testing.T, wallet sdkwallet.Interface, target string) (*http.Response, string) {
	t.Helper()
	response, err := authhttp.New(wallet).Fetch(context.Background(), target, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("AuthFetch %s: %v", target, err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestAdminOperatorAuthenticationInterop(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: "operator-token",
		Admin: AdminConfig{OperatorKeys: []string{operatorHex}, Mode: "standard"},
	})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	defer server.Close()

	if response, body := adminAuthFetch(t, operatorWallet, server.URL+"/admin/node"); response.StatusCode != http.StatusOK {
		t.Fatalf("operator status = %d: %s", response.StatusCode, body)
	}
	if response, body := adminAuthFetch(t, nonOperatorWallet, server.URL+"/admin/node"); response.StatusCode != http.StatusForbidden {
		t.Fatalf("non-operator status = %d, want 403: %s", response.StatusCode, body)
	}
	response, err := http.Get(server.URL + "/admin/node") // #nosec G107 -- local interop server
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", response.StatusCode)
	}
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/admin/node", nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("operator token status = %d, want 200", response.StatusCode)
	}
}

func TestAdminPreflightExposesBRC31Headers(t *testing.T) {
	_, _, wallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: wallet})
	t.Cleanup(srv.Close)
	request := httptest.NewRequest(http.MethodOptions, "/admin/settings", nil)
	request.Header.Set("Origin", "https://client.invalid")
	request.Header.Set("Access-Control-Request-Method", http.MethodPatch)
	request.Header.Set("Access-Control-Request-Headers", "x-bsv-auth-signature")
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", recorder.Code)
	}
	for _, name := range []string{"Access-Control-Allow-Headers", "Access-Control-Expose-Headers"} {
		value := strings.ToLower(recorder.Header().Get(name))
		for _, header := range []string{"x-bsv-auth-identity-key", "x-bsv-auth-signature", "x-bsv-auth-request-id"} {
			if !strings.Contains(value, header) {
				t.Errorf("%s = %q, missing %s", name, value, header)
			}
		}
	}
}

func TestAdminTokenOnlyWithoutNodeWallet(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{OperatorKeys: []string{"02" + strings.Repeat("11", 32)}}})
	unauthenticated := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/admin/node", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("no-wallet unauthenticated status = %d, want 401", unauthenticated.Code)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/node", nil)
	request.Header.Set("X-Anvil-Auth", "token")
	authorized := httptest.NewRecorder()
	srv.Handler().ServeHTTP(authorized, request)
	if authorized.Code != http.StatusOK || !strings.Contains(authorized.Body.String(), `"brc31_available":false`) {
		t.Fatalf("token-only response = %d %s", authorized.Code, authorized.Body.String())
	}
}
