package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestRemoteUnlistedPeerIsOmittedFromPublicState(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{PeerExchange: true, MaxExchangePeers: 2})
	manager.peers[identity] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true}
	if err := manager.onTopics(identity, json.RawMessage(`{"prefixes":[""],"unlisted":true}`)); err != nil {
		t.Fatal(err)
	}
	if !manager.PeerIsUnlisted(identity) || len(manager.PeerList()) != 0 {
		t.Fatalf("unlisted peer exposed: bit=%v list=%+v", manager.PeerIsUnlisted(identity), manager.PeerList())
	}

	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://peer.example/mesh"}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(key)
	manager.observePeerAdvert(heartbeat)
	if status := manager.PeerExchangeStatus(); status.Candidates != 0 {
		t.Fatalf("unlisted peer became exchange candidate: %+v", status)
	}
}

func TestKnownUnlistedHeartbeatIsNeitherStoredNorForwarded(t *testing.T) {
	memberKey, _ := ec.NewPrivateKey()
	unlistedKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	unlistedID := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	openID := fmt.Sprintf("%x", openKey.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	left, right := newMemoryHomeTransportPair()
	memberPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, memberKey), Transport: left})
	openPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, openKey), Transport: right})
	received := make(chan []byte, 4)
	openPeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- payload
		return nil
	})
	if err := memberPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := openPeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = memberPeer.Stop(); _ = openPeer.Stop() })
	manager := NewManager(ManagerConfig{Store: store})
	manager.peers[openID] = &MeshPeer{Peer: memberPeer, IdentityPK: openKey.PubKey(), admitted: true}
	manager.interests[openID] = []string{"mesh:heartbeat"}
	manager.peers[unlistedID] = &MeshPeer{IdentityPK: unlistedKey.PubKey(), admitted: true}
	if err := manager.onTopics(unlistedID, json.RawMessage(`{"prefixes":[""],"unlisted":true}`)); err != nil {
		t.Fatal(err)
	}

	heartbeat := func(timestamp int64) {
		env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: `{}`, TTL: 300, Timestamp: timestamp}
		env.Sign(unlistedKey)
		raw, marshalErr := env.Marshal()
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := manager.onData(unlistedID, raw); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat(time.Now().Unix())
	delete(manager.peers, unlistedID)
	heartbeat(time.Now().Unix() + 1)
	if count := store.PublicTopics()["mesh:heartbeat"]; count != 0 {
		t.Fatalf("stored %d known-unlisted heartbeats", count)
	}
	select {
	case payload := <-received:
		t.Fatalf("forwarded known-unlisted heartbeat to open peer: %x", payload)
	default:
	}
}

type unlistedSHIPDirectory struct {
	stored []SHIPPeerInfo
	listed []SHIPPeerInfo
}

func (d *unlistedSHIPDirectory) ForEachSHIP(fn func(string, string, string, string, string) bool) {
	for _, entry := range d.listed {
		if !fn(entry.IdentityPub, entry.Domain, entry.NodeName, entry.Version, entry.Topic) {
			return
		}
	}
}
func (d *unlistedSHIPDirectory) AddSHIPPeerFromGossip(identity, domain, nodeName, version, topic string) error {
	d.stored = append(d.stored, SHIPPeerInfo{IdentityPub: identity, Domain: domain, NodeName: nodeName, Version: version, Topic: topic})
	return nil
}
func (*unlistedSHIPDirectory) RemoveSHIPPeerByIdentity(string) {}

func TestThirdPartySHIPNamingKnownUnlistedIdentityIsDropped(t *testing.T) {
	unlistedKey, _ := ec.NewPrivateKey()
	unlistedID := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	directory := &unlistedSHIPDirectory{}
	manager := NewManager(ManagerConfig{OverlayDir: directory})
	manager.peers[unlistedID] = &MeshPeer{IdentityPK: unlistedKey.PubKey(), admitted: true}
	if err := manager.onTopics(unlistedID, json.RawMessage(`{"unlisted":true}`)); err != nil {
		t.Fatal(err)
	}
	entry := SHIPPeerInfo{
		IdentityPub: strings.ToUpper(fmt.Sprintf("%x", unlistedKey.PubKey().Uncompressed())),
		Domain:      "https://hidden.invalid", Topic: "topic",
	}
	raw, _ := json.Marshal(SHIPSyncPayload{Peers: []SHIPPeerInfo{entry}})
	if err := manager.onSHIPSync("third-party", raw); err != nil {
		t.Fatal(err)
	}
	if len(directory.stored) != 0 {
		t.Fatalf("stored third-party SHIP entry for known-unlisted identity: %+v", directory.stored)
	}
	directory.listed = []SHIPPeerInfo{entry}
	manager.announceSHIP(nil, "ordinary-peer") // an empty filtered announcement must not reach the nil writer
}

func TestPublicConnectionHistoryStaysFilteredAfterUnlistedDisconnect(t *testing.T) {
	log, err := NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{ConnectionLog: log})
	manager.recordConnectionEvent(ConnectionEvent{Event: "connected", Endpoint: "wss://hidden.invalid/mesh"})
	manager.peers[identity] = &MeshPeer{IdentityPK: key.PubKey(), Endpoint: "wss://hidden.invalid/mesh", admitted: true}
	if err := manager.onTopics(identity, json.RawMessage(`{"unlisted":true}`)); err != nil {
		t.Fatal(err)
	}
	manager.recordConnectionEvent(ConnectionEvent{Event: "identified", Endpoint: "wss://hidden.invalid/mesh", Identity: identity})
	delete(manager.peers, identity)
	manager.recordConnectionEvent(ConnectionEvent{Event: "disconnected", Endpoint: "wss://hidden.invalid/mesh", Identity: identity})
	manager.recordConnectionEvent(ConnectionEvent{Event: "connected", Endpoint: "wss://listed.invalid/mesh", Identity: "listed"})

	public := manager.RecentPublicConnections(20)
	if len(public) != 1 || public[0].Identity != "listed" {
		t.Fatalf("public history after disconnect = %+v, want only listed event", public)
	}
	if full := manager.RecentConnections(20); len(full) != 4 {
		t.Fatalf("operator history lost events: %+v", full)
	}
}

func TestKnownUnlistedSetIsBoundedOldestFirstAndClearedByListedBit(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	for i := 0; i <= maxKnownUnlisted; i++ {
		manager.setPeerUnlisted(fmt.Sprintf("02%064x", i), true)
	}
	oldest := fmt.Sprintf("02%064x", 0)
	newest := fmt.Sprintf("02%064x", maxKnownUnlisted)
	if count := manager.knownUnlistedCount(); count != maxKnownUnlisted {
		t.Fatalf("known-unlisted size = %d, want cap %d", count, maxKnownUnlisted)
	}
	if manager.PeerIsUnlisted(oldest) || !manager.PeerIsUnlisted(newest) {
		t.Fatalf("oldest-first eviction failed: oldest=%v newest=%v", manager.PeerIsUnlisted(oldest), manager.PeerIsUnlisted(newest))
	}
	manager.setPeerUnlisted(newest, false)
	if manager.PeerIsUnlisted(newest) {
		t.Fatal("later interest announcement without unlisted bit did not clear identity")
	}
	if knownUnlistedTTL <= 6*time.Hour {
		t.Fatalf("known-unlisted TTL %s does not outlast SHIP TTL", knownUnlistedTTL)
	}
}

func TestUnlistedTargetsOnlyExplicitMembers(t *testing.T) {
	memberKey, _ := ec.NewPrivateKey()
	classKey, _ := ec.NewPrivateKey()
	memberID := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	classID := fmt.Sprintf("%x", classKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{
		AllowedPeers: []string{memberID},
		Classes:      []PeerClass{{Name: "feed", Peers: []string{classID}, ReceiveTopics: []string{"public:"}}},
		Unlisted:     true,
	})
	manager.peers[memberID] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: memberKey.PubKey(), admitted: true}
	manager.peers[classID] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: classKey.PubKey(), admitted: true}
	targets := manager.memberSendPeers("")
	if len(targets) != 1 || targets[0].identity != memberID {
		t.Fatalf("member targets = %+v, want only %s", targets, memberID)
	}
	if manager.PeerExchangeAdvertisedURL() != "" {
		t.Fatal("unlisted node advertised a peer-exchange URL")
	}
}

func TestKnownUnlistedHeartbeatIsRefusedAtForwardChokePoint(t *testing.T) {
	unlistedKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	unlistedID := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	openID := fmt.Sprintf("%x", openKey.PubKey().Compressed())
	left, right := newMemoryHomeTransportPair()
	sender := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, unlistedKey), Transport: left})
	receiver := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, openKey), Transport: right})
	received := make(chan []byte, 1)
	receiver.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- payload
		return nil
	})
	if err := sender.Start(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Stop(); _ = receiver.Stop() })

	manager := NewManager(ManagerConfig{})
	manager.peers[openID] = &MeshPeer{Peer: sender, IdentityPK: openKey.PubKey(), admitted: true}
	manager.interests[openID] = []string{"mesh:heartbeat"}
	manager.setPeerUnlisted(unlistedID, true)
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(unlistedKey)
	raw, _ := heartbeat.Marshal()
	manager.forwardToInterested("relay", heartbeat.Topic, raw, envelope.EgressPublicOK)
	select {
	case payload := <-received:
		t.Fatalf("forward choke point sent known-unlisted heartbeat: %x", payload)
	case <-time.After(100 * time.Millisecond):
	}
}
