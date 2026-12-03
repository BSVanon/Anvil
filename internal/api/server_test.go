package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

func testServer(t *testing.T) *Server {
	return testServerWithConfig(t, nil)
}

func testServerWithConfig(t *testing.T, configure func(*ServerConfig)) *Server {
	t.Helper()

	hdir, _ := os.MkdirTemp("", "anvil-api-headers-*")
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, err := headers.NewTestStore(hdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })

	pdir, _ := os.MkdirTemp("", "anvil-api-proofs-*")
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, err := spv.NewProofStore(pdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })

	validator := spv.NewValidator(hs)
	logger := slog.Default()
	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, nil, logger)
	edir, _ := os.MkdirTemp("", "anvil-api-envs-*")
	t.Cleanup(func() { os.RemoveAll(edir) })
	es, _ := envelope.NewStore(edir, 3600, 65536)
	t.Cleanup(func() { es.Close() })

	cfg := ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es,
		Validator: validator, Broadcaster: broadcaster, AuthToken: "test-token", Logger: logger,
	}
	if configure != nil {
		configure(&cfg)
	}
	return NewServer(cfg)
}

// testServerNoAuth creates a server with no auth token configured.
func testServerNoAuth(t *testing.T) *Server {
	t.Helper()

	hdir, _ := os.MkdirTemp("", "anvil-api-headers-*")
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, err := headers.NewTestStore(hdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })

	pdir, _ := os.MkdirTemp("", "anvil-api-proofs-*")
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, err := spv.NewProofStore(pdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })

	edir, _ := os.MkdirTemp("", "anvil-api-envs-*")
	t.Cleanup(func() { os.RemoveAll(edir) })
	es, _ := envelope.NewStore(edir, 3600, 65536)
	t.Cleanup(func() { es.Close() })

	validator := spv.NewValidator(hs)
	logger := slog.Default()
	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, nil, logger)
	return NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es,
		Validator: validator, Broadcaster: broadcaster, Logger: logger,
	}) // empty token
}

// --- Open read endpoints ---

func TestStatusEndpoint(t *testing.T) {
	srv := testServer(t)
	srv.identityPub = "02imported-identity"
	req := httptest.NewRequest("GET", "/status", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]interface{}
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["node"] != "anvil" {
		t.Fatalf("expected node=anvil, got %v", resp["node"])
	}
	if resp["identity_key"] != "02imported-identity" {
		t.Fatalf("expected /status identity_key, got %v", resp["identity_key"])
	}
	h := resp["headers"].(map[string]interface{})
	if h["height"].(float64) != 0 {
		t.Fatalf("expected height 0, got %v", h["height"])
	}
}

func TestStatusIncludesSPVAndSyncDetails(t *testing.T) {
	srv := testServer(t)
	srv.headerSyncStatus = func() headers.SyncStats {
		return headers.SyncStats{
			LastSource:    "seed.bitcoinsv.io:8333",
			LastAttemptAt: "2026-03-29T01:00:00Z",
			LastSuccessAt: "2026-03-29T01:00:02Z",
			LastTip:       100,
		}
	}
	srv.spvProofSource = "arc+woc-fallback"

	req := httptest.NewRequest("GET", "/status", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}

	headersInfo := resp["headers"].(map[string]interface{})
	if headersInfo["sync_lag_secs"] == nil {
		t.Fatal("expected sync_lag_secs in headers")
	}
	syncInfo := headersInfo["sync"].(map[string]interface{})
	if syncInfo["last_source"] != "p2p" {
		t.Fatalf("the public last_source is its kind only, got %v", syncInfo["last_source"])
	}
	// The operator view keeps the full value.
	opReq := httptest.NewRequest("GET", "/status", nil)
	opReq.Header.Set("X-Anvil-Auth", "test-token")
	opW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(opW, opReq)
	if !strings.Contains(opW.Body.String(), `"last_source":"seed.bitcoinsv.io:8333"`) {
		t.Fatalf("the operator view lost the full last_source: %s", opW.Body.String())
	}

	spvInfo := resp["spv"].(map[string]interface{})
	if spvInfo["proof_source"] != "arc+woc-fallback" {
		t.Fatalf("expected proof_source, got %v", spvInfo["proof_source"])
	}
}
