package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/gossip"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// newMeshServer serves a gossip manager's mesh handler and returns its URL.
func newMeshServer(t *testing.T, m *gossip.Manager) string {
	t.Helper()
	ts := httptest.NewServer(m.MeshHandler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// authGet performs a BRC-31-authenticated GET and returns the decoded JSON
// body, the status and the x-bsv-auth-identity-key response header.
func authGet(t *testing.T, w sdkwallet.Interface, url string) (map[string]any, int, string) {
	t.Helper()
	resp, err := authhttp.New(w).Fetch(context.Background(), url, &authhttp.SimplifiedFetchRequestOptions{Method: "GET"})
	if err != nil {
		t.Fatalf("AuthFetch %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, resp.StatusCode, resp.Header.Get("x-bsv-auth-identity-key")
}
