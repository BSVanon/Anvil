package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A node reply that fails still came down the wire: a refused status, a body
// that does not decode and a node that is not the one asked for all count toward
// the run's byte limit, as one that is kept does. Otherwise a peer could keep a
// run downloading until its time limit by serving only replies it knows fail.
func TestGASPRunBytesCountFailedReplies(t *testing.T) {
	const padding = 30000
	other := transaction.NewTransaction()
	other.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	mismatched, err := json.Marshal(&gasp.Node{RawTx: other.Hex(), OutputIndex: 0, TxMetadata: strings.Repeat("a", padding)})
	if err != nil {
		t.Fatal(err)
	}
	replies := map[string]func(http.ResponseWriter){
		"refused status": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("e", padding)))
		},
		// Read whole, then refused: a field of the wrong type.
		"undecodable body": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"rawTx":5,"txMetadata":"` + strings.Repeat("a", padding) + `"}`))
		},
		"wrong node": func(w http.ResponseWriter) { _, _ = w.Write(mismatched) },
	}
	for name, reply := range replies {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reply(w) }))
			t.Cleanup(server.Close)
			counter := &gaspRunBytes{limit: 1 << 40, cancel: func(error) {}}
			ctx := withGASPRunBytes(t.Context(), counter)
			remote := newGASPNodeCacheRemote(engine.NewOverlayGASPRemote(server.URL, "tm_test", gaspReplyCountingClient{base: server.Client()}, 8))
			graph := &transaction.Outpoint{Txid: chainhash.Hash{1}, Index: 0}
			want := &transaction.Outpoint{Txid: chainhash.Hash{2}, Index: 0}
			if node, err := remote.RequestNode(ctx, graph, want, false); err == nil {
				t.Fatalf("the reply was accepted: %+v", node)
			}
			if got := counter.used.Load(); got < padding {
				t.Fatalf("a failed reply of at least %d bytes counted %d toward the run's limit", padding, got)
			}
		})
	}
}
