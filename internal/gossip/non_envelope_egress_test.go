package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/quick"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

var nonEnvelopeSendPaths = []sendPath{
	sendSHIP, sendSlash, sendMessage, sendHomeRecord, sendACME, sendTransaction,
}

func TestNonEnvelopeEgressDecisionFullTable(t *testing.T) {
	floors := []envelope.EgressFloor{envelope.EgressPublicOK, envelope.EgressMembersOnly, 0}
	destinations := []envelopeDestination{
		destinationMember, destinationPrivateClass, destinationPublicClass, destinationOpen,
	}
	for _, floor := range floors {
		for _, destination := range destinations {
			want := floor == envelope.EgressPublicOK || destination == destinationMember
			if got := allowNonEnvelopeEgress(floor, destination); got != want {
				t.Fatalf("allowNonEnvelopeEgress(%d, %d) = %t, want %t", floor, destination, got, want)
			}
		}
	}
}

func TestNonEnvelopeEgressPropertyCoversEverySendPath(t *testing.T) {
	property := func(sourceByte, duplicateByte, destinationByte, pathByte uint8) bool {
		source := egressPropertySource(sourceByte % 5)
		first := envelope.EgressPublicOK
		if source == propertyMember || source == propertyPrivateClass {
			first = envelope.EgressMembersOnly
		}
		// A generated duplicate is either absent, protected-first, or
		// public-first. The first accepted copy owns the floor.
		switch duplicateByte % 3 {
		case 1:
			first = envelope.EgressMembersOnly
		case 2:
			first = envelope.EgressPublicOK
		}
		destination := envelopeDestination(destinationByte % 4)
		path := allApplicationSendPaths[int(pathByte)%len(allApplicationSendPaths)]
		if allowClassEnvelopePath(path) {
			return true // MB's real-handler property owns the envelope paths.
		}
		allowed := allowNonEnvelopeEgress(first, destination)
		if destination == destinationPrivateClass || destination == destinationPublicClass {
			allowed = false // allowPeerSend keeps every non-envelope class path closed.
		}
		if first != envelope.EgressPublicOK && destination != destinationMember && allowed {
			return false
		}
		if first == envelope.EgressPublicOK && (destination == destinationOpen || destination == destinationMember) && !allowed {
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

func TestNonEnvelopeCentralWriterHonorsFloorForEveryPath(t *testing.T) {
	for _, path := range nonEnvelopeSendPaths {
		t.Run(string(path), func(t *testing.T) {
			open, openTarget, openReceived := newFloorWriterHarness(t, false)
			if sent := open.sendPayloadToTargetsWithFloor([]byte("protected"), []peerSendTarget{openTarget}, path, envelope.EgressMembersOnly); sent != 0 {
				t.Fatalf("protected send to open destination = %d", sent)
			}
			select {
			case payload := <-openReceived:
				t.Fatalf("open destination received protected %s payload %q", path, payload)
			default:
			}
			if sent := open.sendPayloadToTargetsWithFloor([]byte("public"), []peerSendTarget{openTarget}, path, envelope.EgressPublicOK); sent != 1 {
				t.Fatalf("public send to open destination = %d, want 1", sent)
			}
			member, memberTarget, memberReceived := newFloorWriterHarness(t, true)
			if sent := member.sendPayloadToTargetsWithFloor([]byte("protected"), []peerSendTarget{memberTarget}, path, envelope.EgressMembersOnly); sent != 1 {
				t.Fatalf("protected send to member = %d, want 1", sent)
			}
			select {
			case payload := <-memberReceived:
				if string(payload) != "protected" {
					t.Fatalf("member payload = %q", payload)
				}
			default:
				t.Fatal("member did not receive protected payload")
			}
		})
	}
}

func newFloorWriterHarness(t *testing.T, member bool) (*Manager, peerSendTarget, <-chan []byte) {
	t.Helper()
	localKey, _ := ec.NewPrivateKey()
	remoteKey, _ := ec.NewPrivateKey()
	remoteID := fmt.Sprintf("%x", remoteKey.PubKey().Compressed())
	allowed := []string(nil)
	if member {
		allowed = []string{remoteID}
	}
	manager := NewManager(ManagerConfig{IdentityKey: localKey, AllowedPeers: allowed})
	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	remotePeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, remoteKey), Transport: right})
	received := make(chan []byte, 4)
	remotePeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	if err := localPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := remotePeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = localPeer.Stop()
		_ = remotePeer.Stop()
	})
	return manager, peerSendTarget{peer: localPeer, identityPK: remoteKey.PubKey(), identity: remoteID}, received
}

func TestSHIPSelectionProtectsMemberAndUntaggedEntries(t *testing.T) {
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	memberKey, _ := ec.NewPrivateKey()
	localKey, _ := ec.NewPrivateKey()
	memberID := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	localID := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	if err := directory.AddSHIPPeerFromGossipOrigin(memberID, "member.example", "member", "1", "topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(localID, "local.example", "local", "1", "topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	openDestination, _ := ec.NewPrivateKey()
	openID := fmt.Sprintf("%x", openDestination.PubKey().Compressed())
	open := NewManager(ManagerConfig{OverlayDir: directory, LocalPubkeys: []string{localID}})
	openSelected := open.selectSHIPForDestination(open.allSHIPEgressEntries(false), openID)
	if len(openSelected) != 1 || openSelected[0].IdentityPub != localID {
		t.Fatalf("open SHIP selection = %+v, want only local entry", openSelected)
	}
	memberDestination, _ := ec.NewPrivateKey()
	memberDestinationID := fmt.Sprintf("%x", memberDestination.PubKey().Compressed())
	closed := NewManager(ManagerConfig{OverlayDir: directory, LocalPubkeys: []string{localID}, AllowedPeers: []string{memberDestinationID}})
	memberSelected := closed.selectSHIPForDestination(closed.allSHIPEgressEntries(false), memberDestinationID)
	if len(memberSelected) != 2 {
		t.Fatalf("member SHIP selection count = %d, want 2", len(memberSelected))
	}
}

func TestSHIPAnnounceAndForwardUsePerDestinationSelection(t *testing.T) {
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	memberKey, _ := ec.NewPrivateKey()
	localKey, _ := ec.NewPrivateKey()
	memberID := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	localID := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	for _, entry := range []struct {
		identity string
		domain   string
	}{
		{memberID, "member.example"},
		{localID, "local.example"},
	} {
		if err := directory.AddSHIPPeerFromGossipOrigin(entry.identity, entry.domain, "node", "1", "topic", envelope.MemberOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	entries := []SHIPPeerInfo{
		{IdentityPub: memberID, Domain: "member.example", NodeName: "node", Version: "1", Topic: "topic"},
		{IdentityPub: localID, Domain: "local.example", NodeName: "node", Version: "1", Topic: "topic"},
	}
	for _, test := range []struct {
		name   string
		member bool
		want   int
	}{
		{"open", false, 1},
		{"member", true, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, target, received := newFloorWriterHarness(t, test.member)
			manager.overlayDir = directory
			manager.localPubkeys[localID] = struct{}{}
			manager.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
			if err := manager.sendControl(target.peer, target.identityPK, interestControl{Prefixes: []string{""}}); err != nil {
				t.Fatal(err)
			}
			<-received
			manager.announceSHIP(target.peer, target.identity)
			assertSHIPFrameCount(t, received, test.want)
			manager.forwardSHIPToAll("", SHIPSyncPayload{Peers: entries})
			assertSHIPFrameCount(t, received, test.want)
		})
	}
}

func assertSHIPFrameCount(t *testing.T, received <-chan []byte, want int) {
	t.Helper()
	select {
	case raw := <-received:
		message, err := Decode(raw)
		if err != nil || message.Type != MsgSHIPSync {
			t.Fatalf("SHIP frame = %s, %v", raw, err)
		}
		var payload SHIPSyncPayload
		if err := json.Unmarshal(message.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Peers) != want {
			t.Fatalf("SHIP entries = %+v, want %d", payload.Peers, want)
		}
	default:
		t.Fatal("destination received no SHIP frame")
	}
}

func TestMessageFloorBlocksOpenRelayAndHomeForwardAfterRestart(t *testing.T) {
	manager, target, received := newFloorWriterHarness(t, false)
	manager.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	sender, _ := ec.NewPrivateKey()
	message := messaging.Message{
		MessageID: "protected", Sender: fmt.Sprintf("%x", sender.PubKey().Compressed()), Recipient: target.identity,
		MessageBox: "box", Body: "protected", Timestamp: 1,
	}
	manager.relayMessageForward("", MsgForwardPayload{Message: message}, envelope.EgressMembersOnly)
	select {
	case payload := <-received:
		t.Fatalf("open peer received protected relay %s", payload)
	default:
	}

	path := t.TempDir()
	store, err := messaging.NewStore(path, messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if inserted, err := store.Deliver(&message, message.Sender, envelope.EgressMembersOnly); err != nil || !inserted {
		t.Fatalf("store protected message = %t, %v", inserted, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = messaging.NewStore(path, messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	stored, err := store.List(target.identity, "box")
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored messages = %+v, %v", stored, err)
	}
	payload, _ := Encode(MsgForward, MsgForwardPayload{Message: stored[0].Message})
	manager.sendPayloadToTargetsWithFloor(payload, manager.selectedForwardPeers(target.identity, ""), sendMessage, stored[0].EgressFloor)
	select {
	case leaked := <-received:
		t.Fatalf("open home received protected message after restart: %s", leaked)
	default:
	}

	local := message
	local.MessageID, local.Body = "local", "local"
	if sent := manager.ForwardMessage(&local); sent != 1 {
		t.Fatalf("local API message sent to %d open peers, want 1", sent)
	}
	select {
	case <-received:
	default:
		t.Fatal("open peer did not receive local API message")
	}
}

func TestProtectedPeerAdvertRequiresMemberIdentityAndCannotUpdateOpenCandidate(t *testing.T) {
	identityKey, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", identityKey.PubKey().Compressed())
	now := time.Now()
	env := func(endpoint string, timestamp int64) *envelope.Envelope {
		return &envelope.Envelope{Topic: "mesh:heartbeat", Pubkey: identity, Payload: `{"mesh_url":"` + endpoint + `"}`, Timestamp: timestamp}
	}
	open := NewManager(ManagerConfig{PeerExchange: true, MaxExchangePeers: 8})
	open.observePeerAdvert(env("wss://closed.example/mesh", now.Unix()), envelope.EgressMembersOnly)
	if len(open.pex.candidates) != 0 {
		t.Fatal("protected non-member heartbeat created a candidate")
	}
	open.observePeerAdvert(env("wss://public.example/mesh", now.Add(-time.Minute).Unix()), envelope.EgressPublicOK)
	open.observePeerAdvert(env("wss://closed.example/mesh", now.Unix()), envelope.EgressMembersOnly)
	if got := open.pex.candidates[identity].URL; got != "wss://public.example/mesh" {
		t.Fatalf("protected heartbeat updated open candidate to %q", got)
	}
	closed := NewManager(ManagerConfig{PeerExchange: true, MaxExchangePeers: 8, AllowedPeers: []string{identity}})
	closed.observePeerAdvert(env("wss://member.example/mesh", now.Unix()), envelope.EgressMembersOnly)
	if got := closed.pex.candidates[identity]; got == nil || got.URL != "wss://member.example/mesh" {
		t.Fatalf("protected member candidate = %+v", got)
	}
}

func TestPeerAdvertUsesFirstStoredHeartbeatFloor(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	publisher, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://closed.example/mesh"}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	env.Sign(publisher)
	if err := store.IngestFrom(env, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(ManagerConfig{Store: store, PeerExchange: true, MaxExchangePeers: 8})
	raw, _ := env.Marshal()
	if err := manager.onData("open-duplicate", raw); err != nil {
		t.Fatal(err)
	}
	if len(manager.pex.candidates) != 0 {
		t.Fatal("later open duplicate lifted stored protected heartbeat floor")
	}
}

func TestBroadcastACMEChallengeRefusesOpenPeer(t *testing.T) {
	manager, target, received := newFloorWriterHarness(t, false)
	manager.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	if sent := manager.BroadcastACMEChallenge("token+http-01", []byte("value"), time.Now().Add(time.Minute)); sent != 0 {
		t.Fatalf("ACME challenge sent to %d open peers", sent)
	}
	select {
	case payload := <-received:
		t.Fatalf("open peer received ACME challenge %s", payload)
	default:
	}
	member, memberTarget, memberReceived := newFloorWriterHarness(t, true)
	member.peers[memberTarget.identity] = &MeshPeer{Peer: memberTarget.peer, IdentityPK: memberTarget.identityPK, admitted: true}
	if sent := member.BroadcastACMEChallenge("token+http-01", []byte("value"), time.Now().Add(time.Minute)); sent != 1 {
		t.Fatalf("ACME challenge sent to %d members, want 1", sent)
	}
	select {
	case <-memberReceived:
	default:
		t.Fatal("allowed member did not receive ACME challenge")
	}
}

func TestNonEnvelopeWireGoldensUnchanged(t *testing.T) {
	tests := []struct {
		name    string
		kind    MessageType
		payload any
		golden  string
	}{
		{"SHIP", MsgSHIPSync, SHIPSyncPayload{Peers: []SHIPPeerInfo{{IdentityPub: "02aa", Domain: "node.example", NodeName: "node", Version: "3.8.0", Topic: "topic"}}}, `{"type":"ship_sync","data":{"peers":[{"identity_pub":"02aa","domain":"node.example","node_name":"node","version":"3.8.0","topic":"topic"}]}}`},
		{"message", MsgForward, MsgForwardPayload{Message: messaging.Message{MessageID: "id", Sender: "sender", Recipient: "recipient", MessageBox: "box", Body: "body", Timestamp: 7}, Signature: "sig", OriginNode: "origin"}, `{"type":"msg_forward","data":{"message":{"messageId":"id","sender":"sender","recipient":"recipient","messageBox":"box","body":"body","timestamp":7},"signature":"sig","originNode":"origin"}}`},
		{"tx announce", MsgTxAnnounce, TxAnnouncePayload{TxID: "txid", Size: 9}, `{"type":"tx_announce","data":{"txid":"txid","size":9}}`},
		{"tx request", MsgTxRequest, TxRequestPayload{TxID: "txid"}, `{"type":"tx_request","data":{"txid":"txid"}}`},
		{"tx response", MsgTxResponse, TxResponsePayload{TxID: "txid", RawHex: "00ff"}, `{"type":"tx_response","data":{"txid":"txid","raw_hex":"00ff"}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := Encode(test.kind, test.payload)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.golden {
				t.Fatalf("wire frame = %s\nwant       = %s", got, test.golden)
			}
		})
	}
}
