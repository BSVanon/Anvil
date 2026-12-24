package gossip

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func pathWriteCount(s *steadyStateScenario, path sendPath) int {
	s.writesMu.Lock()
	defer s.writesMu.Unlock()
	total := 0
	for _, count := range s.writes[path] {
		total += count
	}
	return total
}

func TestRealHandlerSHIPFloorAcrossTopologyChanges(t *testing.T) {
	member := newSteadyStateScenario(t, "closed")
	_, entryID := newID(t)
	entry := SHIPPeerInfo{IdentityPub: entryID, Domain: "peer.example", NodeName: "node", Version: "1", Topic: "topic:handler"}
	frame, _ := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: []SHIPPeerInfo{entry}})
	if err := member.manager.handleMessage(member.sourceID, member.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}

	open := newSteadyStateScenario(t, "open")
	open.manager.overlayDir = member.directory
	open.resetWrites()
	for identity, peer := range open.manager.peers {
		open.manager.announceSHIP(peer.Peer, identity)
	}
	if got := pathWriteCount(open, sendSHIP); got != 0 {
		t.Fatalf("member-origin SHIP reached open peers through central writer %d times", got)
	}

	if err := open.manager.handleMessage(open.sourceID, open.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	if floor := member.directory.SHIPFloor(entryID, entry.Domain, entry.Topic); floor != envelope.EgressPublicOK {
		t.Fatalf("same-domain open arrival did not promote SHIP floor: %d", floor)
	}
	open.resetWrites()
	for identity, peer := range open.manager.peers {
		open.manager.announceSHIP(peer.Peer, identity)
	}
	open.assertPath(t, sendSHIP, "")

	member.manager.overlayDir = member.directory
	if err := member.manager.onSHIPSync(member.sourceID, mustMessageData(t, frame)); err != nil {
		t.Fatal(err)
	}
	if floor := member.directory.SHIPFloor(entryID, entry.Domain, entry.Topic); floor != envelope.EgressPublicOK {
		t.Fatalf("later member arrival downgraded public SHIP floor: %d", floor)
	}
}

func TestRealHandlerMessageFloorSurvivesRestartToOpenMode(t *testing.T) {
	member := newSteadyStateScenario(t, "closed")
	messageStore, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer messageStore.Close()
	member.manager.SetMsgStore(messageStore)
	senderKey, senderID := newID(t)
	_, recipientID := newID(t)
	message := &messaging.Message{
		MessageID: "member-first", Sender: senderID, Recipient: recipientID,
		MessageBox: "box", Body: "protected", Timestamp: recentTimestamp(),
	}
	frame, _ := Encode(MsgForward, legacyForward(t, senderKey, message))
	if err := member.manager.handleMessage(member.sourceID, member.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	stored, err := messageStore.List(recipientID, "box")
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored member message = %+v, %v", stored, err)
	}

	open := newSteadyStateScenario(t, "open")
	payload, _ := Encode(MsgForward, MsgForwardPayload{Message: stored[0].Message})
	open.manager.sendPayloadToTargetsWithFloor(
		payload, open.manager.selectedForwardPeers(recipientID, ""), sendMessage, stored[0].EgressFloor,
	)
	if got := pathWriteCount(open, sendMessage); got != 0 {
		t.Fatalf("stored member message reached open peers through central writer %d times", got)
	}
	open.manager.SetMsgStore(messageStore)
	if err := open.manager.handleMessage(open.sourceID, open.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	stored, _ = messageStore.List(recipientID, "box")
	if stored[0].EgressFloor != envelope.EgressMembersOnly {
		t.Fatalf("public duplicate lifted stored member message floor to %d", stored[0].EgressFloor)
	}

	publicMessage := *message
	publicMessage.MessageID, publicMessage.Body = "public", "public"
	publicFrame, _ := Encode(MsgForward, legacyForward(t, senderKey, &publicMessage))
	if err := open.manager.handleMessage(open.sourceID, open.sourceKey.PubKey(), publicFrame); err != nil {
		t.Fatal(err)
	}
	open.assertPath(t, sendMessage, open.sourceID)
	if err := member.manager.handleMessage(member.sourceID, member.sourceKey.PubKey(), publicFrame); err != nil {
		t.Fatal(err)
	}
	stored, _ = messageStore.List(recipientID, "box")
	for _, record := range stored {
		if record.MessageID == publicMessage.MessageID && record.EgressFloor != envelope.EgressPublicOK {
			t.Fatalf("member duplicate lowered stored public message floor to %d", record.EgressFloor)
		}
	}
}

func TestRealHandlerTransactionFloorSurvivesTopologyChange(t *testing.T) {
	member := newSteadyStateScenario(t, "closed")
	txid := fmt.Sprintf("%064x", 41)
	raw, _ := json.Marshal(TxResponsePayload{TxID: txid, RawHex: "01"})
	if err := member.manager.onTxResponse(member.sourceID, raw); err != nil {
		t.Fatal(err)
	}
	open := newSteadyStateScenario(t, "open")
	open.manager.txMempool = member.mempool
	open.manager.AnnounceTx(txid, 1, "")
	if got := pathWriteCount(open, sendTransaction); got != 0 {
		t.Fatalf("member-origin transaction reached open peers through central writer %d times", got)
	}
	if err := open.manager.onTxResponse(open.sourceID, raw); err != nil {
		t.Fatal(err)
	}
	if _, floor, _ := member.mempool.GetWithFloor(txid); floor != envelope.EgressMembersOnly {
		t.Fatalf("public duplicate lifted member transaction floor to %d", floor)
	}

	publicTxID := fmt.Sprintf("%064x", 42)
	publicRaw, _ := json.Marshal(TxResponsePayload{TxID: publicTxID, RawHex: "02"})
	if err := open.manager.onTxResponse(open.sourceID, publicRaw); err != nil {
		t.Fatal(err)
	}
	open.assertPath(t, sendTransaction, open.sourceID)
	member.manager.txMempool = open.mempool
	if err := member.manager.onTxResponse(member.sourceID, publicRaw); err != nil {
		t.Fatal(err)
	}
	if _, floor, _ := member.mempool.GetWithFloor(publicTxID); floor != envelope.EgressPublicOK {
		t.Fatalf("member duplicate lowered public transaction floor to %d", floor)
	}
}

func TestRealHandlersDropNonEnvelopeClassArrivals(t *testing.T) {
	for _, mode := range []string{"open-private-class", "open-public-class"} {
		t.Run(mode, func(t *testing.T) {
			scenario := newSteadyStateScenario(t, mode)
			_, target := newID(t)
			_, messageSender := newID(t)
			frames := []struct {
				path  sendPath
				frame []byte
			}{
				{sendSHIP, mustEncode(t, MsgSHIPSync, SHIPSyncPayload{Peers: []SHIPPeerInfo{{IdentityPub: target, Domain: "peer.example", Topic: "topic:class"}}})},
				{sendMessage, mustEncode(t, MsgForward, MsgForwardPayload{Message: messaging.Message{MessageID: "class", Sender: messageSender, Recipient: target, MessageBox: "box", Body: "body", Timestamp: 1}, Signature: "00"})},
				{sendHomeRecord, mustEncode(t, MsgHomeClaim, HomeClaimPayload{})},
				{sendSlash, mustEncode(t, MsgSlashWarning, SlashWarningPayload{Reporter: scenario.classID, Target: target, Reason: SlashBadProof, Timestamp: 1})},
				{sendACME, mustEncode(t, MsgACMEChallenge, ACMEChallengePayload{Key: "key", Expires: 1})},
				{sendTransaction, mustEncode(t, MsgTxResponse, TxResponsePayload{TxID: fmt.Sprintf("%064x", 9), RawHex: "01"})},
			}
			for _, generated := range frames {
				for range 2 {
					if err := scenario.manager.handleMessage(scenario.classID, scenario.classKey.PubKey(), generated.frame); err != nil {
						t.Fatal(err)
					}
				}
				if got := pathWriteCount(scenario, generated.path); got != 0 {
					t.Fatalf("%s class arrival wrote %d application frames", generated.path, got)
				}
			}
		})
	}
}

func TestRealHeartbeatHandlerUsesStoredFloorForPEX(t *testing.T) {
	private := newSteadyStateScenario(t, "open-private-class")
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://peer.example/mesh"}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(private.classKey)
	raw, _ := heartbeat.Marshal()
	frame, _ := Encode(MsgData, json.RawMessage(raw))
	if err := private.manager.handleMessage(private.classID, private.classKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	private.manager.pex.mu.Lock()
	_, leaked := private.manager.pex.candidates[private.classID]
	private.manager.pex.mu.Unlock()
	if leaked {
		t.Fatal("private-class heartbeat created a public PEX candidate")
	}

	public := newSteadyStateScenario(t, "open-public-class")
	heartbeat.Timestamp++
	heartbeat.Sign(public.classKey)
	raw, _ = heartbeat.Marshal()
	frame, _ = Encode(MsgData, json.RawMessage(raw))
	if err := public.manager.handleMessage(public.classID, public.classKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	public.manager.pex.mu.Lock()
	_, found := public.manager.pex.candidates[public.classID]
	public.manager.pex.mu.Unlock()
	if !found {
		t.Fatal("public-class heartbeat did not create a PEX candidate")
	}
}

func TestRealHandlersRetainHomeSlashAndACMEBoundaries(t *testing.T) {
	t.Run("home", func(t *testing.T) {
		member := newSteadyStateScenario(t, "closed")
		store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
			MaxMembers: 10, MaxTTL: 3600, AllowedHomes: member.normalIDs,
		})
		member.manager.SetMsgStore(store)
		member.manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry})
		memberKey, _ := newID(t)
		record := signedGossipHomeRecord(t, memberKey, []string{member.sourceID}, time.Now().UnixMilli())
		frame, _ := Encode(MsgHomeClaim, HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
		if err := member.manager.handleMessage(member.sourceID, member.sourceKey.PubKey(), frame); err != nil {
			t.Fatal(err)
		}
		member.assertPath(t, sendHomeRecord, "")
		if got := pathWriteCount(member, sendHomeRecord); got != 2*len(member.normalIDs) {
			t.Fatalf("home handler central writes = %d (%+v), want %d", got, member.writes[sendHomeRecord], 2*len(member.normalIDs))
		}
	})

	t.Run("slash", func(t *testing.T) {
		open := newSteadyStateScenario(t, "open-public-class")
		_, target := newID(t)
		warning := SlashWarningPayload{Target: target, Reporter: open.sourceID, Reason: SlashBadProof, Timestamp: time.Now().Unix()}
		frame, _ := Encode(MsgSlashWarning, warning)
		if err := open.manager.handleMessage(open.sourceID, open.sourceKey.PubKey(), frame); err != nil {
			t.Fatal(err)
		}
		if got := pathWriteCount(open, sendSlash); got != 0 {
			t.Fatalf("received slash warning was relayed %d times", got)
		}
		open.manager.broadcastSlashWarning(target, SlashBadProof, "local")
		open.assertPath(t, sendSlash, "")
	})

	t.Run("acme", func(t *testing.T) {
		member := newSteadyStateScenario(t, "closed")
		applied := 0
		member.manager.SetACMEChallengeHook(func(string, string, []byte, time.Time) { applied++ })
		frame, _ := Encode(MsgACMEChallenge, ACMEChallengePayload{Key: "key", Value: []byte("value"), Expires: time.Now().Add(time.Minute).Unix()})
		if err := member.manager.handleMessage(member.sourceID, member.sourceKey.PubKey(), frame); err != nil {
			t.Fatal(err)
		}
		if applied != 1 || pathWriteCount(member, sendACME) != 0 {
			t.Fatalf("received ACME applied/writes = %d/%d, want 1/0", applied, pathWriteCount(member, sendACME))
		}
		if sent := member.manager.BroadcastACMEChallenge("key", []byte("value"), time.Now().Add(time.Minute)); sent != len(member.normalIDs) {
			t.Fatalf("local ACME sent to %d members, want %d", sent, len(member.normalIDs))
		}
		member.assertPath(t, sendACME, "")
	})
}

func TestMalformedSHIPProvenanceFailsClosedAtRealSelection(t *testing.T) {
	for name, malformed := range map[string][]byte{
		"invalid-json":  []byte("{"),
		"wrong-version": []byte(`{"version":2,"domain":"peer.example","floor":1}`),
		"empty":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			directory, err := overlay.NewDirectory(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			_, entryID := newID(t)
			if err := directory.AddSHIPPeerFromGossipOrigin(entryID, "peer.example", "node", "1", "topic", envelope.OpenOrigin()); err != nil {
				t.Fatal(err)
			}
			iter := directory.DB().NewIterator(util.BytesPrefix([]byte("so2:")), nil)
			if !iter.Next() {
				t.Fatal("missing SHIP side record")
			}
			key := append([]byte(nil), iter.Key()...)
			iter.Release()
			if err := directory.DB().Put(key, malformed, nil); err != nil {
				t.Fatal(err)
			}
			_, openID := newID(t)
			open := NewManager(ManagerConfig{OverlayDir: directory})
			if selected := open.selectSHIPForDestination(open.allSHIPEgressEntries(false), openID); len(selected) != 0 {
				t.Fatalf("open selected malformed provenance: %+v", selected)
			}
			_, memberID := newID(t)
			member := NewManager(ManagerConfig{OverlayDir: directory, AllowedPeers: []string{memberID}})
			if selected := member.selectSHIPForDestination(member.allSHIPEgressEntries(false), memberID); len(selected) != 1 {
				t.Fatalf("member selection count = %d, want 1", len(selected))
			}
		})
	}
}

func mustMessageData(t *testing.T, frame []byte) json.RawMessage {
	t.Helper()
	message, err := Decode(frame)
	if err != nil {
		t.Fatal(err)
	}
	return message.Data
}

func mustEncode(t *testing.T, kind MessageType, payload any) []byte {
	t.Helper()
	frame, err := Encode(kind, payload)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}
