package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

func TestMemberGASPRoutesClassifyAuthenticatedIdentity(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, memberHex, memberWallet := newKeyWallet(t)
	_, _, outsiderWallet := newKeyWallet(t)
	var calls atomic.Int64
	protected := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"protected":true}`)
	})
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		MemberGASP: MemberGASPConfig{SyncResponse: protected, ForeignNode: protected, AllowedPeers: []string{"  " + strings.ToUpper(memberHex) + "  "}},
	})
	t.Cleanup(srv.Close)

	memberClient := authhttp.New(memberWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
	outsiderClient := authhttp.New(outsiderWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
	paths := []string{"/member/requestSyncResponse", "/member/requestForeignGASPNode"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			plain := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"probe":"must-not-echo"}`))
			srv.Handler().ServeHTTP(plain, req)
			if plain.Code != http.StatusUnauthorized || plain.Body.String() != memberUnauthorizedBody {
				t.Fatalf("unauthenticated = %d %q", plain.Code, plain.Body.String())
			}
			status, body := directAdminFetch(t, outsiderClient, http.MethodPost, path, map[string]any{"probe": "must-not-echo"}, map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_test"})
			if status != http.StatusForbidden || body != memberForbiddenBody {
				t.Fatalf("non-member = %d %q", status, body)
			}
			status, body = directAdminFetch(t, memberClient, http.MethodPost, path, map[string]any{"probe": true}, map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_test"})
			if status != http.StatusOK || body != `{"protected":true}` {
				t.Fatalf("member = %d %q", status, body)
			}
		})
	}
	if calls.Load() != int64(len(paths)) {
		t.Fatalf("protected handler calls = %d, want %d", calls.Load(), len(paths))
	}
}

func TestMemberGASPEmptyAllowlistAndPreflight(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, _, callerWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		MemberGASP: MemberGASPConfig{SyncResponse: http.NotFoundHandler(), ForeignNode: http.NotFoundHandler()},
	})
	t.Cleanup(srv.Close)
	client := authhttp.New(callerWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
	status, body := directAdminFetch(t, client, http.MethodPost, "/member/requestSyncResponse", map[string]any{}, map[string]string{"Content-Type": "application/json"})
	if status != http.StatusForbidden || body != memberForbiddenBody {
		t.Fatalf("empty allowlist = %d %q", status, body)
	}

	preflight := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/member/requestForeignGASPNode", nil)
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	srv.Handler().ServeHTTP(preflight, req)
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d allow-origin=%q", preflight.Code, preflight.Header().Get("Access-Control-Allow-Origin"))
	}
}
