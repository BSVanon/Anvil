package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/envelope"
)

type egressPropertySource uint8

const (
	propertyLocal egressPropertySource = iota
	propertyOpen
	propertyMember
	propertyPrivateClass
	propertyPublicClass
)

type egressPropertyHarness struct {
	manager          *Manager
	store            *envelope.Store
	source           egressPropertySource
	sourceID         string
	destinationID    string
	destinationKey   *ec.PrivateKey
	classDestination bool
	received         chan []byte
}

func newEgressPropertyHarness(t *testing.T, source egressPropertySource, classDestination bool) *egressPropertyHarness {
	t.Helper()
	localKey, _ := ec.NewPrivateKey()
	sourceKey, _ := ec.NewPrivateKey()
	destinationKey, _ := ec.NewPrivateKey()
	sourceID := fmt.Sprintf("%x", sourceKey.PubKey().Compressed())
	destinationID := fmt.Sprintf("%x", destinationKey.PubKey().Compressed())

	classes := make([]PeerClass, 0, 2)
	if source == propertyPrivateClass || source == propertyPublicClass {
		exposure := "private"
		if source == propertyPublicClass {
			exposure = "public"
		}
		classes = append(classes, PeerClass{
			Name: "source", Peers: []string{sourceID}, ReceiveTopics: []string{"topic:", "outside:"}, Exposure: exposure,
			RatePerSec: 1_000_000, RateBurst: 10_000,
		})
	}
	if classDestination {
		classes = append(classes, PeerClass{
			Name: "destination", Peers: []string{destinationID}, ReceiveTopics: []string{"unused:"},
			SendTopics: []string{"topic:"}, SendDenyTopics: []string{"topic:denied:"},
			Exposure: "public", RatePerSec: 1_000_000, RateBurst: 10_000,
		})
	}
	var allowed []string
	if source == propertyMember {
		allowed = []string{sourceID}
	}

	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), Store: store, IdentityKey: localKey,
		LocalInterests: []string{""}, AllowedPeers: allowed, Classes: classes,
		RatePerSec: 1_000_000, RateBurst: 10_000,
	})

	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	destinationPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, destinationKey), Transport: right})
	received := make(chan []byte, 32)
	destinationPeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	if err := localPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := destinationPeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = localPeer.Stop()
		_ = destinationPeer.Stop()
	})
	manager.peers[destinationID] = &MeshPeer{Peer: localPeer, IdentityPK: destinationKey.PubKey(), admitted: true}
	manager.interests[destinationID] = []string{""}
	return &egressPropertyHarness{
		manager: manager, store: store, source: source, sourceID: sourceID,
		destinationID: destinationID, destinationKey: destinationKey,
		classDestination: classDestination, received: received,
	}
}

func (h *egressPropertyHarness) ingestSource(env *envelope.Envelope) bool {
	if h.source == propertyLocal {
		if err := h.store.Ingest(env); err != nil {
			return false
		}
		h.manager.BroadcastEnvelope(env)
		return true
	}
	raw, err := env.Marshal()
	if err != nil {
		return false
	}
	if h.manager.onData(h.sourceID, raw) != nil {
		return false
	}
	_, stored := h.store.StoredOriginFor(env)
	return stored
}

func (h *egressPropertyHarness) ingestLocalDuplicate(env *envelope.Envelope) bool {
	raw, err := env.Marshal()
	if err != nil {
		return false
	}
	duplicate, err := envelope.UnmarshalEnvelope(raw)
	if err != nil || h.store.Ingest(duplicate) != nil {
		return false
	}
	h.manager.BroadcastEnvelope(duplicate)
	return true
}

func (h *egressPropertyHarness) drain() []Message {
	var messages []Message
	for {
		select {
		case payload := <-h.received:
			var message Message
			if json.Unmarshal(payload, &message) == nil {
				messages = append(messages, message)
			}
		default:
			return messages
		}
	}
}

func propertyMessagesContainEnvelope(messages []Message, messageType MessageType, id string) bool {
	for _, message := range messages {
		if message.Type != messageType {
			continue
		}
		if messageType == MsgData {
			env, err := envelope.UnmarshalEnvelope(message.Data)
			if err == nil && envelope.CursorFor(env).ID == id {
				return true
			}
		}
		if messageType == MsgDataResponse {
			var response DataResponsePayload
			if json.Unmarshal(message.Data, &response) != nil {
				continue
			}
			for _, env := range response.Envelopes {
				if envelope.CursorFor(env).ID == id {
					return true
				}
			}
		}
	}
	return false
}

func TestEnvelopeEgressProperty(t *testing.T) {
	harnesses := make(map[[2]uint8]*egressPropertyHarness)
	for source := propertyLocal; source <= propertyPublicClass; source++ {
		harnesses[[2]uint8{uint8(source), 1}] = newEgressPropertyHarness(t, source, true)
		if source != propertyMember {
			harnesses[[2]uint8{uint8(source), 0}] = newEgressPropertyHarness(t, source, false)
		}
	}
	key, _ := ec.NewPrivateKey()
	var sequence atomic.Uint64
	property := func(sourceByte, destinationByte, policyByte, duplicateByte, pullByte, pathByte uint8) bool {
		source := egressPropertySource(sourceByte % 5)
		classDestination := destinationByte%2 == 1 || source == propertyMember
		harness := harnesses[[2]uint8{uint8(source), boolByte(classDestination)}]
		harness.drain()
		sequenceNumber := sequence.Add(1)
		policy := policyByte % 3
		topic := fmt.Sprintf("topic:allowed:%d", sequenceNumber)
		if policy == 1 {
			topic = fmt.Sprintf("topic:denied:%d", sequenceNumber)
		} else if policy == 2 {
			topic = fmt.Sprintf("outside:%d", sequenceNumber)
		}
		env := &envelope.Envelope{
			Type: "data", Topic: topic, Payload: fmt.Sprintf("%d", sequenceNumber),
			TTL: 300, Timestamp: time.Now().Unix(),
		}
		env.Sign(key)
		duplicateOrder := duplicateByte % 3
		if duplicateOrder == 2 && !harness.ingestLocalDuplicate(env) {
			return false
		}
		if !harness.ingestSource(env) {
			return false
		}
		if duplicateOrder == 1 && !harness.ingestLocalDuplicate(env) {
			return false
		}

		protectedSource := source == propertyMember || source == propertyPrivateClass
		publicFloor := !protectedSource || duplicateOrder == 2
		policyAllows := !classDestination || policy == 0
		wantEnvelope := publicFloor && policyAllows
		selectedPath := allApplicationSendPaths[int(pathByte)%len(allApplicationSendPaths)]
		if classDestination && harness.manager.allowPeerSend(harness.destinationID, selectedPath) != allowClassEnvelopePath(selectedPath) {
			return false
		}
		id := envelope.CursorFor(env).ID
		if pullByte%2 == 0 {
			return propertyMessagesContainEnvelope(harness.drain(), MsgData, id) == wantEnvelope
		}
		harness.drain()
		requestTopic := topic
		if classDestination && policy == 1 {
			requestTopic = "topic"
		}
		raw, _ := json.Marshal(DataRequestPayload{Topic: requestTopic, Limit: 10})
		if harness.manager.onDataRequest(harness.destinationID, harness.destinationKey.PubKey(), raw) != nil {
			return false
		}
		if propertyMessagesContainEnvelope(harness.drain(), MsgDataResponse, id) != wantEnvelope {
			return false
		}
		if classDestination && policy == 1 {
			page, _ := harness.manager.queryCatchUpPage(requestTopic, 10, envelope.PageCursor{}, harness.destinationID)
			for _, candidate := range page {
				if envelope.CursorFor(candidate).ID == id {
					return false
				}
			}
		}
		return true
	}
	for _, input := range [][6]uint8{
		{uint8(propertyPrivateClass), 0, 0, 0, 0, 0}, // protected push to open
		{uint8(propertyOpen), 1, 1, 0, 1, 0},         // per-envelope catch-up deny
		{uint8(propertyMember), 1, 0, 2, 1, 0},       // public-first duplicate in catch-up
	} {
		if !property(input[0], input[1], input[2], input[3], input[4], input[5]) {
			t.Fatalf("system property failed for fixed input %v", input)
		}
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

func boolByte(value bool) uint8 {
	if value {
		return 1
	}
	return 0
}
