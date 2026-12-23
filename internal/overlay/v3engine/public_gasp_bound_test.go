package v3engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// sizedNodeStorage reports a stored transaction's size from metadata alone and
// holds no outputs, so a request that passes the reservation answers 404.
type sizedNodeStorage struct {
	engine.Storage
	raw, proof int64
}

func (s *sizedNodeStorage) FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
	return nil, engine.ErrNotFound
}

func (s *sizedNodeStorage) GASPNodeSize(context.Context, *chainhash.Hash) (int64, int64, error) {
	return s.raw, s.proof, nil
}

func publicNodeRequest(t *testing.T, handlers *Handlers) *httptest.ResponseRecorder {
	t.Helper()
	txid := transaction.NewTransaction().TxID()
	body := `{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`
	request := httptest.NewRequest(http.MethodPost, "/requestForeignGASPNode", bytes.NewBufferString(body))
	request.Header.Set("X-BSV-Topic", "tm_public_bound")
	response := httptest.NewRecorder()
	handlers.RequestForeignGASPNode(response, request)
	return response
}

// The unsigned reply to /requestForeignGASPNode holds the node's hex strings
// and the encoder's buffer, about four bytes for each byte of the transaction
// and proof. The route reserves that from the guard from the stored size, as
// the member route does: with the guard's pool held by other work, a large node
// answers busy before it is built; a small one is served as before.
func TestPublicGASPNodeReservesItsReplyFromTheGuard(t *testing.T) {
	// A pool of 64 MiB with 50 MiB held by another request.
	guard := routeguard.New(64<<20, 4, 4, time.Millisecond)
	holderRequest := httptest.NewRequest(http.MethodPost, "/x", nil)
	holderRequest.RemoteAddr = "198.51.100.7:1234"
	holder, err := guard.Begin(httptest.NewRecorder(), holderRequest, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(holder.Close)
	if err := holder.Reserve(t.Context(), 50<<20); err != nil {
		t.Fatal(err)
	}

	large := NewHandlers(&engine.Engine{Storage: &sizedNodeStorage{raw: 10 << 20}})
	large.Guard = guard
	if response := publicNodeRequest(t, large); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a 10 MiB node with the guard's pool held answered %d %q, want 503 before the node is built", response.Code, response.Body.String())
	}
	if guard.Reserved() != 50<<20 {
		t.Fatalf("the refused request left %d bytes reserved, want only the holder's %d", guard.Reserved()-(50<<20), 50<<20)
	}

	small := NewHandlers(&engine.Engine{Storage: &sizedNodeStorage{raw: 1000, proof: 200}})
	small.Guard = guard
	if response := publicNodeRequest(t, small); response.Code != http.StatusNotFound {
		t.Fatalf("a small node answered %d %q, want it served (404 here: no such output)", response.Code, response.Body.String())
	}

	huge := NewHandlers(&engine.Engine{Storage: &sizedNodeStorage{raw: MaxMemberGASPNodeResponseBytes}})
	huge.Guard = guard
	if response := publicNodeRequest(t, huge); response.Code != MemberGASPNodeTooLargeStatus {
		t.Fatalf("a node over the reply cap answered %d, want %d", response.Code, MemberGASPNodeTooLargeStatus)
	}
}
