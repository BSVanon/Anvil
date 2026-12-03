package v3engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestCompletedBackfillMissingNodeSizeGetsPermanentResponses(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if _, err := store.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	guard := routeguard.New(32<<20, 4, 4, time.Millisecond)
	handlers := NewHandlers(&engine.Engine{Storage: store})
	handlers.Guard = guard
	txid := transaction.NewTransaction().TxID()
	body := []byte(`{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`)

	for _, test := range []struct {
		name   string
		member bool
	}{
		{name: "signed member", member: true},
		{name: "unsigned public"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/requestForeignGASPNode", bytes.NewReader(body))
			request.Header.Set("X-BSV-Topic", "tm_precheck")
			if test.member {
				ticket, err := guard.Begin(httptest.NewRecorder(), request, true)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(ticket.Close)
				request = request.WithContext(routeguard.WithResponseTicket(request.Context(), ticket))
			}
			response := httptest.NewRecorder()
			if test.member {
				handlers.MemberRequestForeignGASPNode(response, request)
			} else {
				handlers.RequestForeignGASPNode(response, request)
			}
			if response.Code != http.StatusGone {
				t.Fatalf("response = %d %q, want permanent refusal", response.Code, response.Body.String())
			}
		})
	}
}
