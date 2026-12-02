package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/pkg/brc"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type steadyStateScenario struct {
	manager   *Manager
	directory *overlay.Directory
	store     *envelope.Store
	mempool   *TxRelayMempool
	localKey  *ec.PrivateKey
	sourceKey *ec.PrivateKey
	sourceID  string
	normalIDs []string
	classID   string
	classKey  *ec.PrivateKey
	writesMu  sync.Mutex
	writes    map[sendPath]map[string]int
}

func newSteadyStateScenario(t *testing.T, mode string) *steadyStateScenario {
	t.Helper()
	localKey, localID := newID(t)
	sourceKey, sourceID := newID(t)
	firstKey, firstID := newID(t)
	secondKey, secondID := newID(t)
	classKey, classID := newID(t)
	normalIDs := []string{sourceID, firstID, secondID}
	var allowed []string
	var classes []PeerClass
	if mode == "closed" {
		allowed = append([]string(nil), normalIDs...)
	}
	if mode == "open-public-class" || mode == "open-private-class" {
		exposure := "public"
		if mode == "open-private-class" {
			exposure = "private"
		}
		classes = []PeerClass{{
			Name: "class", Peers: []string{classID}, ReceiveTopics: []string{"topic:", "mesh:"},
			SendTopics: []string{"topic:"}, Exposure: exposure, RatePerSec: 1_000_000, RateBurst: 10_000,
		}}
	} else {
		classID, classKey = "", nil
	}
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	pool := txrelay.NewMempool()
	scenario := &steadyStateScenario{
		directory: directory, store: store, mempool: NewTxRelayMempool(pool), localKey: localKey,
		sourceKey: sourceKey, sourceID: sourceID, normalIDs: normalIDs, classID: classID, classKey: classKey,
		writes: make(map[sendPath]map[string]int),
	}
	scenario.manager = NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey, Store: store,
		OverlayDir: directory, TxMempool: scenario.mempool, PeerExchange: true,
		AllowedPeers: allowed, Classes: classes, LocalPubkeys: []string{localID},
		LocalInterests: []string{""}, RatePerSec: 1_000_000, RateBurst: 10_000,
	})
	scenario.manager.applicationWriteHook = func(identity string, path sendPath, _ []byte) {
		scenario.writesMu.Lock()
		defer scenario.writesMu.Unlock()
		if scenario.writes[path] == nil {
			scenario.writes[path] = make(map[string]int)
		}
		scenario.writes[path][identity]++
	}
	keys := map[string]*ec.PrivateKey{sourceID: sourceKey, firstID: firstKey, secondID: secondKey}
	for _, identity := range scenario.normalIDs {
		scenario.addPeer(t, identity, keys[identity])
	}
	if classID != "" {
		scenario.addPeer(t, classID, classKey)
	}
	return scenario
}

func (s *steadyStateScenario) addPeer(t *testing.T, identity string, key *ec.PrivateKey) {
	t.Helper()
	left, right := newMemoryHomeTransportPair()
	local := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, s.localKey), Transport: left})
	remote := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, key), Transport: right})
	remote.ListenForGeneralMessages(func(context.Context, *ec.PublicKey, []byte) error { return nil })
	if err := local.Start(); err != nil {
		t.Fatal(err)
	}
	if err := remote.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Stop(); _ = remote.Stop() })
	s.manager.peers[identity] = &MeshPeer{Peer: local, IdentityPK: key.PubKey(), admitted: true}
	s.manager.interests[identity] = []string{""}
}

func (s *steadyStateScenario) resetWrites() {
	s.writesMu.Lock()
	s.writes = make(map[sendPath]map[string]int)
	s.writesMu.Unlock()
}

func (s *steadyStateScenario) assertPath(t *testing.T, path sendPath, exclude string) {
	t.Helper()
	s.writesMu.Lock()
	defer s.writesMu.Unlock()
	for _, identity := range s.normalIDs {
		if identity != exclude && s.writes[path][identity] == 0 {
			t.Fatalf("%s did not reach non-class peer %s", path, truncate(identity))
		}
	}
	if s.classID != "" && s.writes[path][s.classID] != 0 {
		t.Fatalf("%s reached receive-only class peer", path)
	}
}

func TestEverydayNonEnvelopeTrafficMatchesOpenAndClosedMesh(t *testing.T) {
	for _, mode := range []string{"open", "open-public-class", "open-private-class", "closed"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("ship", func(t *testing.T) { exerciseSteadySHIP(t, newSteadyStateScenario(t, mode)) })
			t.Run("message", func(t *testing.T) { exerciseSteadyMessage(t, newSteadyStateScenario(t, mode)) })
			t.Run("transaction", func(t *testing.T) { exerciseSteadyTransaction(t, newSteadyStateScenario(t, mode)) })
			t.Run("pex", func(t *testing.T) { exerciseSteadyPEX(t, newSteadyStateScenario(t, mode)) })
		})
	}
}

func exerciseSteadySHIP(t *testing.T, s *steadyStateScenario) {
	t.Helper()
	discoveredKey, discoveredID := newID(t)
	script, _, err := brc.BuildSHIPScript(discoveredKey, "discovered.example", "topic:steady")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.directory.AddSHIPPeer(&overlay.PeerEntry{IdentityPub: discoveredID, Domain: "discovered.example", Topic: "topic:steady"}, script); err != nil {
		t.Fatal(err)
	}
	for identity, peer := range s.manager.peers {
		s.manager.announceSHIP(peer.Peer, identity)
	}
	s.assertPath(t, sendSHIP, "")

	s.resetWrites()
	_, forwardID := newID(t)
	frame, _ := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: []SHIPPeerInfo{{IdentityPub: forwardID, Domain: "forward.example", Topic: "topic:steady"}}})
	if err := s.manager.handleMessage(s.sourceID, s.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	s.assertPath(t, sendSHIP, s.sourceID)
	s.resetWrites()
	localID := hex.EncodeToString(s.localKey.PubKey().Compressed())
	localScript, _, _ := brc.BuildSHIPScript(s.localKey, "local.example", "topic:steady")
	if err := s.directory.AddSHIPPeer(&overlay.PeerEntry{IdentityPub: localID, Domain: "local.example", Topic: "topic:steady"}, localScript); err != nil {
		t.Fatal(err)
	}
	s.manager.ReannounceToAll()
	s.assertPath(t, sendSHIP, "")
}

func exerciseSteadyMessage(t *testing.T, s *steadyStateScenario) {
	t.Helper()
	senderKey, senderID := newID(t)
	_, recipientID := newID(t)
	local := &messaging.Message{MessageID: "steady-local", Sender: senderID, Recipient: recipientID, MessageBox: "box", Body: "local", Timestamp: 1}
	if sent := s.manager.ForwardMessage(local); sent != len(s.normalIDs) {
		t.Fatalf("local message sent to %d non-class peers, want %d", sent, len(s.normalIDs))
	}
	s.assertPath(t, sendMessage, "")

	s.resetWrites()
	incoming := *local
	incoming.MessageID, incoming.Body = "steady-incoming", "incoming"
	raw, _ := Encode(MsgForward, legacyForward(t, senderKey, &incoming))
	if err := s.manager.handleMessage(s.sourceID, s.sourceKey.PubKey(), raw); err != nil {
		t.Fatal(err)
	}
	s.assertPath(t, sendMessage, s.sourceID)
}

func exerciseSteadyTransaction(t *testing.T, s *steadyStateScenario) {
	t.Helper()
	localTxID := fmt.Sprintf("%064x", 1)
	if !s.mempool.AddWithFloor(localTxID, []byte{1}, envelope.EgressPublicOK) {
		t.Fatal("local transaction was not added")
	}
	s.manager.AnnounceTx(localTxID, 1, "")
	s.assertPath(t, sendTransaction, "")

	s.resetWrites()
	incomingTxID := fmt.Sprintf("%064x", 2)
	raw, _ := json.Marshal(TxResponsePayload{TxID: incomingTxID, RawHex: "02"})
	if err := s.manager.onTxResponse(s.sourceID, raw); err != nil {
		t.Fatal(err)
	}
	s.assertPath(t, sendTransaction, s.sourceID)
}

func exerciseSteadyPEX(t *testing.T, s *steadyStateScenario) {
	t.Helper()
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://peer.example/mesh"}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(s.sourceKey)
	rawEnvelope, _ := heartbeat.Marshal()
	frame, _ := Encode(MsgData, json.RawMessage(rawEnvelope))
	if err := s.manager.handleMessage(s.sourceID, s.sourceKey.PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	s.manager.pex.mu.Lock()
	_, found := s.manager.pex.candidates[s.sourceID]
	s.manager.pex.mu.Unlock()
	if !found {
		t.Fatal("real heartbeat handler did not create a PEX candidate")
	}
}
