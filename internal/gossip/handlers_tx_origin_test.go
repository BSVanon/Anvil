package gossip

import (
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestTxResponseStoresIngressFloor(t *testing.T) {
	pool := newMockMempool()
	manager := NewManager(ManagerConfig{AllowedPeers: []string{"member"}, TxMempool: pool})
	raw, _ := json.Marshal(TxResponsePayload{
		TxID:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RawHex: "00ff",
	})
	if err := manager.onTxResponse("member", raw); err != nil {
		t.Fatal(err)
	}
	_, floor, ok := pool.GetWithFloor("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if !ok {
		t.Fatal("mesh response missing from mempool")
	}
	if floor != envelope.EgressMembersOnly {
		t.Fatalf("mesh response floor = %d, want members_only", floor)
	}
}

func TestTxRequestAndAnnounceApplyStoredFloor(t *testing.T) {
	txid := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	request, _ := json.Marshal(TxRequestPayload{TxID: txid})

	open, target, received := newFloorWriterHarness(t, false)
	pool := newMockMempool()
	pool.AddWithFloor(txid, []byte{0x00, 0xff}, envelope.EgressMembersOnly)
	open.txMempool = pool
	open.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	if err := open.onTxRequest(target.identity, target.identityPK, request); err != nil {
		t.Fatal(err)
	}
	open.AnnounceTx(txid, 2, "")
	select {
	case payload := <-received:
		t.Fatalf("open peer received protected tx frame %s", payload)
	default:
	}

	member, memberTarget, memberReceived := newFloorWriterHarness(t, true)
	memberPool := newMockMempool()
	memberPool.AddWithFloor(txid, []byte{0x00, 0xff}, envelope.EgressMembersOnly)
	member.txMempool = memberPool
	member.peers[memberTarget.identity] = &MeshPeer{Peer: memberTarget.peer, IdentityPK: memberTarget.identityPK, admitted: true}
	if err := member.onTxRequest(memberTarget.identity, memberTarget.identityPK, request); err != nil {
		t.Fatal(err)
	}
	select {
	case payload := <-memberReceived:
		message, err := Decode(payload)
		if err != nil || message.Type != MsgTxResponse {
			t.Fatalf("member tx response = %s, %v", payload, err)
		}
	default:
		t.Fatal("member did not receive protected tx response")
	}
}
