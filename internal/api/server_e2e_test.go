package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// gullibleTracker accepts any merkle root for end-to-end testing.
type gullibleTracker struct{}

func (g *gullibleTracker) IsValidRootForHeight(_ context.Context, _ *chainhash.Hash, _ uint32) (bool, error) {
	return true, nil
}
func (g *gullibleTracker) CurrentHeight(_ context.Context) (uint32, error) {
	return 999999, nil
}

func testServerGullible(t *testing.T) *Server {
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

	// Use gullible tracker so BUMP verification always succeeds
	validator := spv.NewValidator(&gullibleTracker{})
	logger := slog.Default()
	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, nil, logger)
	return NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es,
		Validator: validator, Broadcaster: broadcaster, AuthToken: "test-token", Logger: logger,
	})
}

func buildTestBEEF(t *testing.T) []byte {
	t.Helper()
	parent := transaction.NewTransaction()
	parent.Version = 1
	s, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	parent.AddOutput(&transaction.TransactionOutput{
		Satoshis:      1000,
		LockingScript: s,
	})
	txidHash := parent.TxID()
	boolTrue := true
	parent.MerklePath = transaction.NewMerklePath(100, [][]*transaction.PathElement{
		{
			{Offset: 0, Hash: txidHash, Txid: &boolTrue},
			{Offset: 1, Duplicate: &boolTrue},
		},
	})
	child := transaction.NewTransaction()
	child.Version = 1
	child.AddInput(&transaction.TransactionInput{
		SourceTXID:        txidHash,
		SourceTxOutIndex:  0,
		SequenceNumber:    0xffffffff,
		SourceTransaction: parent,
	})
	s2, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	child.AddOutput(&transaction.TransactionOutput{
		Satoshis:      900,
		LockingScript: s2,
	})
	beefBytes, err := child.BEEF()
	if err != nil {
		t.Fatalf("encode BEEF: %v", err)
	}
	return beefBytes
}

func TestEndToEndBroadcastThenRetrieve(t *testing.T) {
	srv := testServerGullible(t)
	beefBytes := buildTestBEEF(t)

	// POST /broadcast with valid BEEF
	req := httptest.NewRequest("POST", "/broadcast", bytes.NewReader(beefBytes))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("broadcast: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp BroadcastResponse
	json.NewDecoder(w.Body).Decode(&resp)
	if resp.TxID == "" {
		t.Fatal("expected non-empty txid")
	}
	if resp.Confidence != spv.ConfidenceSPVVerified {
		t.Fatalf("expected spv_verified, got %s", resp.Confidence)
	}
	if !resp.Stored {
		t.Fatal("expected stored=true for verified BEEF")
	}
	if !resp.Mempool {
		t.Fatal("expected mempool=true")
	}

	// GET /tx/{txid}/beef should return the stored BEEF
	req2 := httptest.NewRequest("GET", "/tx/"+resp.TxID+"/beef", nil)
	w2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w2, req2)

	if w2.Code != http.StatusOK {
		t.Fatalf("get beef: expected 200, got %d: %s", w2.Code, w2.Body.String())
	}

	var beefResp map[string]interface{}
	json.NewDecoder(w2.Body).Decode(&beefResp)
	if beefResp["txid"] != resp.TxID {
		t.Fatalf("expected txid %s, got %v", resp.TxID, beefResp["txid"])
	}
	if beefResp["beef"] == nil || beefResp["beef"] == "" {
		t.Fatal("expected non-empty beef hex in response")
	}

	t.Logf("e2e success: txid=%s confidence=%s stored=%v", resp.TxID, resp.Confidence, resp.Stored)
}

// --- Overlay tests ---

func testServerWithOverlay(t *testing.T) *Server {
	t.Helper()

	hdir, _ := os.MkdirTemp("", "anvil-api-headers-*")
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, _ := headers.NewTestStore(hdir)
	t.Cleanup(func() { hs.Close() })

	pdir, _ := os.MkdirTemp("", "anvil-api-proofs-*")
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, _ := spv.NewProofStore(pdir)
	t.Cleanup(func() { ps.Close() })

	edir, _ := os.MkdirTemp("", "anvil-api-envs-*")
	t.Cleanup(func() { os.RemoveAll(edir) })
	es, _ := envelope.NewStore(edir, 3600, 65536)
	t.Cleanup(func() { es.Close() })

	odir, _ := os.MkdirTemp("", "anvil-api-overlay-*")
	t.Cleanup(func() { os.RemoveAll(odir) })
	od, _ := overlay.NewDirectory(odir)
	t.Cleanup(func() { od.Close() })

	validator := spv.NewValidator(hs)
	logger := slog.Default()
	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, nil, logger)
	return NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es, OverlayDir: od,
		Validator: validator, Broadcaster: broadcaster, AuthToken: "test-token", Logger: logger,
	})
}

func overlayTestKey() *ec.PrivateKey {
	key, _ := ec.PrivateKeyFromWif("KwDiBf89QgGbjEhKnhXJuH7LrciVrZi3qYjgd9M7rFU74sHUHy8S")
	return key
}
