package v3engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestSignedMemberNodeReservationCoversMeasuredRetainedBuffers(t *testing.T) {
	node := &gasp.Node{RawTx: strings.Repeat("ab", 4<<20)}
	encoded, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	signingBuffer := append([]byte(nil), encoded...)
	payload, err := authpayload.FromResponse(bytes.Repeat([]byte{1}, 32), authpayload.SimplifiedHttpResponse{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: signingBuffer,
	})
	if err != nil {
		t.Fatal(err)
	}
	measured := int64(cap(encoded) + cap(signingBuffer) + cap(payload))
	reserved := memberGASPNodeSignedReservation(int64(len(encoded)))
	if reserved < measured {
		t.Fatalf("reservation %d is below measured retained buffers %d", reserved, measured)
	}
	t.Logf("encoded=%d retained=%d expansion=%.3fx reserved=%d", len(encoded), measured, float64(measured)/float64(len(encoded)), reserved)
}

func TestMemberGASPNodeSizeBoundCoversLargestLocalBEEFNode(t *testing.T) {
	payloadBytes := int(routeguard.MaxBEEFBody - (2 << 10))
	var tx *transaction.Transaction
	var beefBytes []byte
	for range 4 {
		locking := make(script.Script, 2, payloadBytes+2)
		locking[0], locking[1] = script.OpFALSE, script.OpRETURN
		locking = append(locking, make([]byte, payloadBytes)...)
		tx = transaction.NewTransaction()
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &locking})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		beefBytes, err = beef.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		delta := int(routeguard.MaxBEEFBody) - len(beefBytes)
		if delta == 0 {
			break
		}
		payloadBytes += delta
	}
	if len(beefBytes) != int(routeguard.MaxBEEFBody) {
		t.Fatalf("largest local BEEF fixture = %d bytes, want %d", len(beefBytes), routeguard.MaxBEEFBody)
	}
	node := &gasp.Node{GraphID: &transaction.Outpoint{Txid: *tx.TxID()}, RawTx: tx.Hex(), OutputIndex: 0}
	encoded, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	bound, ok := memberGASPNodeEncodedBound(int64(tx.Size()), 0)
	if !ok || int64(len(encoded)) > bound {
		t.Fatalf("encoded largest node = %d, derived bound = %d, valid=%v", len(encoded), bound, ok)
	}
	if bound > MaxMemberGASPNodeResponseBytes {
		t.Fatalf("largest local node bound = %d, member ceiling = %d", bound, MaxMemberGASPNodeResponseBytes)
	}
}
