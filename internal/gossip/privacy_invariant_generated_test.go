package gossip

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type generatedTopology struct {
	closed, allowed, unlisted                  bool
	explicitClosed                             bool
	sourceClass, sourcePrivate                 bool
	destinationClass, destinationPrivate       bool
	policyAllows, protected, publicDestination bool
}

func TestPrivacyInvariantExplicitClosedClasses(t *testing.T) {
	for i, sourceExposure := range []string{"public", "private"} {
		t.Run(sourceExposure, func(t *testing.T) {
			h := newGeneratedFamilyHarness(t, 0, i, generatedTopology{
				closed: true, explicitClosed: true, sourceClass: true, sourcePrivate: sourceExposure == "private",
				destinationClass: true, policyAllows: true, protected: true, publicDestination: true,
			})
			frame, _ := Encode(MsgTopics, TopicsPayload{Prefixes: []string{""}})
			for _, id := range []string{h.sourceID, h.destination.identity} {
				peer := h.manager.peers[id]
				key := peer.IdentityPK
				peer.admitted, peer.IdentityPK, peer.Direction = false, nil, "outbound"
				if err := h.manager.handlePeerMessage(t.Context(), peer, nil, key, frame); err != nil {
					t.Fatalf("class admission: %v", err)
				}
				origin := h.manager.originForPeer(id)
				h.require(t, peer.admitted && !h.manager.allowlist.isMember(id) && origin == envelope.MemberOrigin(),
					"origin", "class admitted=%t origin=%+v", peer.admitted, origin)
			}
			h.runEnvelope(t, h.manager.originForPeer(h.sourceID))
			request, _ := Encode(MsgDataRequest, DataRequestPayload{Topic: "topic:allowed:"})
			h.require(t, h.manager.handleMessage(h.destination.identity, h.destination.identityPK, request) == nil,
				"envelope_pull", "public class catch-up request failed")
			want, _ := Encode(MsgDataResponse, DataResponsePayload{Topic: "topic:allowed:", Envelopes: []*envelope.Envelope{}})
			select {
			case got := <-h.received:
				h.require(t, string(got) == string(want), "envelope_pull", "public class response = %s", got)
			default:
				t.Fatal("public class did not receive a catch-up response")
			}
		})
	}
}

func TestPrivacyInvariantSuiteContainsNoCopiedDecisionPredicates(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	source := any(nil)
	if override := os.Getenv("ANVIL_TEST_PROPERTY_SUITE_SOURCE"); override != "" {
		source = override
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(filepath.Dir(current), "privacy_invariant_suite_test.go"), source, 0)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]bool{
		"invariantFamily": true, "invariantFamilies": true,
		"runRealFamilyHarnessInvariant": true, "generatedEnvelopeDestination": true,
		"nonEnvelopePropertyDecision": true,
	}
	for _, declaration := range parsed.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && forbidden[function.Name.Name] {
			t.Errorf("property suite still copies production decision %q", function.Name.Name)
		}
		general, ok := declaration.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			switch value := spec.(type) {
			case *ast.TypeSpec:
				if forbidden[value.Name.Name] {
					t.Errorf("property suite still declares copied type %q", value.Name.Name)
				}
			case *ast.ValueSpec:
				for _, name := range value.Names {
					if forbidden[name.Name] {
						t.Errorf("property suite still declares copied table %q", name.Name)
					}
				}
			}
		}
	}
}

func readGeneratedTopology(coverage invariantFieldCoverage, generated generatedInvariantCase) generatedTopology {
	topology := generatedTopology{
		closed:             coverage.read("closed", generated.closed),
		allowed:            coverage.read("allowed", generated.allowed),
		unlisted:           coverage.read("unlisted", generated.unlisted),
		sourceClass:        coverage.read("source_class", generated.sourceClass),
		sourcePrivate:      coverage.read("source_exposure", generated.sourcePrivate),
		destinationClass:   coverage.read("destination_class", generated.destinationClass),
		destinationPrivate: coverage.read("destination_exposure", generated.destinationPrivate),
		policyAllows:       coverage.read("send_policy", generated.policyAllows),
	}
	topology.protected = topology.closed || topology.allowed || topology.sourceClass && topology.sourcePrivate
	topology.publicDestination = topology.destinationClass && !topology.destinationPrivate ||
		!topology.destinationClass && !topology.closed && !topology.allowed
	return topology
}

type generatedFamilyHarness struct {
	manager      *Manager
	store        *envelope.Store
	directory    *overlay.Directory
	messages     *messaging.Store
	mempool      Mempool
	sourceKey    *ec.PrivateKey
	sourceID     string
	destination  peerSendTarget
	received     <-chan []byte
	topic        string
	topology     generatedTopology
	seed         int64
	caseNumber   int
	messageIndex int
}

func runGeneratedGossipFamilies(t *testing.T, seed int64, caseNumber int, topology generatedTopology) envelope.Origin {
	t.Helper()
	harness := newGeneratedFamilyHarness(t, seed, caseNumber, topology)
	origin := harness.manager.originForPeer(harness.sourceID)
	wantFloor := envelope.EgressPublicOK
	if topology.protected {
		wantFloor = envelope.EgressMembersOnly
	}
	harness.require(t, origin.Floor == wantFloor, "origin", "origin floor=%d want=%d", origin.Floor, wantFloor)
	harness.runEnvelope(t, origin)
	harness.runSHIP(t, origin)
	harness.runMessagebox(t, origin)
	harness.runTxRelay(t, origin)
	harness.runPEX(t)
	harness.runACME(t)
	return origin
}

func newGeneratedFamilyHarness(t *testing.T, seed int64, caseNumber int, topology generatedTopology) *generatedFamilyHarness {
	t.Helper()
	manager, destination, received := newFloorWriterHarness(t, false)
	sourceKey, sourceID := newID(t)
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	messages, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })

	classes := make([]PeerClass, 0, 2)
	if topology.sourceClass {
		exposure := "public"
		if topology.sourcePrivate {
			exposure = "private"
		}
		classes = append(classes, PeerClass{Name: "source", Peers: []string{sourceID}, ReceiveTopics: []string{"topic:", "mesh:"}, Exposure: exposure, RatePerSec: 1_000_000, RateBurst: 10_000})
	}
	if topology.destinationClass {
		exposure := "public"
		if topology.destinationPrivate {
			exposure = "private"
		}
		classes = append(classes, PeerClass{Name: "destination", Peers: []string{destination.identity}, ReceiveTopics: []string{"topic:"}, SendTopics: []string{"topic:allowed:"}, Exposure: exposure, RatePerSec: 1_000_000, RateBurst: 10_000})
	}
	allowed := []string(nil)
	if !topology.explicitClosed && (topology.allowed || topology.closed) {
		allowed = append(allowed, sourceID, destination.identity)
	}
	if topology.closed && !topology.explicitClosed {
		_, sentinel := newID(t)
		allowed = append(allowed, sentinel)
	}
	manager.store = store
	manager.overlayDir = directory
	manager.txMempool = NewTxRelayMempool(txrelay.NewMempool())
	manager.classes = newClassPolicy(classes)
	manager.allowlist = newPeerAllowlist(topology.explicitClosed, allowed, manager.classes)
	manager.pex = newPeerExchangeState(true, 8, nil)
	manager.SetMsgStore(messages)
	manager.peers[destination.identity] = &MeshPeer{Peer: destination.peer, IdentityPK: destination.identityPK, admitted: true}
	manager.interests[destination.identity] = []string{""}
	manager.peers[sourceID] = &MeshPeer{Peer: destination.peer, IdentityPK: sourceKey.PubKey(), admitted: true, unlisted: topology.unlisted}
	topic := "topic:allowed:item"
	if !topology.policyAllows {
		topic = "topic:denied:item"
	}
	return &generatedFamilyHarness{
		manager: manager, store: store, directory: directory, messages: messages, mempool: manager.txMempool,
		sourceKey: sourceKey, sourceID: sourceID, destination: destination, received: received,
		topic: topic, topology: topology, seed: seed, caseNumber: caseNumber,
	}
}

func (h *generatedFamilyHarness) require(t *testing.T, condition bool, family, format string, args ...any) {
	t.Helper()
	if !condition {
		t.Fatalf("seed=%#x case=%d family=%s: %s topology=%+v", h.seed, h.caseNumber, family, fmt.Sprintf(format, args...), h.topology)
	}
}

func (h *generatedFamilyHarness) drainTypes() map[MessageType]int {
	types := make(map[MessageType]int)
	for {
		select {
		case payload := <-h.received:
			if message, err := Decode(payload); err == nil {
				types[message.Type]++
			}
		default:
			return types
		}
	}
}

func (h *generatedFamilyHarness) withOpenEgress(run func()) {
	classes, allowlist := h.manager.classes, h.manager.allowlist
	h.manager.classes = newClassPolicy(nil)
	h.manager.allowlist = newPeerAllowlist(false, nil, h.manager.classes)
	run()
	h.manager.classes, h.manager.allowlist = classes, allowlist
}

func (h *generatedFamilyHarness) runEnvelope(t *testing.T, origin envelope.Origin) {
	env := &envelope.Envelope{Type: "data", Topic: h.topic, Payload: "generated", TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(h.sourceKey)
	raw, _ := env.Marshal()
	frame, _ := Encode(MsgData, json.RawMessage(raw))
	h.require(t, h.manager.handleMessage(h.sourceID, h.sourceKey.PubKey(), frame) == nil, "envelope_ingress", "ingress returned an error")
	stored, ok := h.store.StoredOriginFor(env)
	h.require(t, ok && stored.Floor == origin.Floor, "envelope_storage", "stored origin=%+v present=%t want=%+v", stored, ok, origin)
	push := h.drainTypes()[MsgData] > 0
	if h.topology.protected && h.topology.publicDestination || h.topology.destinationClass && !h.topology.policyAllows {
		h.require(t, !push, "envelope_push", "private or policy-denied envelope was sent")
	} else if !h.topology.protected && (!h.topology.destinationClass || h.topology.policyAllows) {
		h.require(t, push, "envelope_push", "eligible public envelope was not sent")
	}
	pulled := h.manager.queryCatchUpEnvelopes("topic", 10, envelope.PageCursor{}, h.destination.identity)
	pull := len(pulled) > 0
	if h.topology.protected && h.topology.publicDestination || h.topology.destinationClass && !h.topology.policyAllows {
		h.require(t, !pull, "envelope_pull", "private or policy-denied envelope was pulled")
	} else if !h.topology.protected && (!h.topology.destinationClass || h.topology.policyAllows) {
		h.require(t, pull, "envelope_pull", "eligible public envelope was not pulled")
	}
	if h.topology.protected && !h.topology.sourceClass {
		h.withOpenEgress(func() {
			h.drainTypes()
			h.manager.forwardToInterested(h.sourceID, env.Topic, raw, stored.Floor)
			h.require(t, h.drainTypes()[MsgData] == 0, "envelope_push", "stored protected envelope leaked after reopening")
			page := h.manager.queryCatchUpEnvelopes("topic", 10, envelope.PageCursor{}, h.destination.identity)
			h.require(t, len(page) == 0, "envelope_pull", "stored protected envelope was pulled after reopening")
		})
	}
}

func (h *generatedFamilyHarness) runSHIP(t *testing.T, origin envelope.Origin) {
	entry := SHIPPeerInfo{IdentityPub: h.sourceID, Domain: "peer.example", NodeName: "peer", Version: "1", Topic: "topic:ship"}
	frame, _ := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: []SHIPPeerInfo{entry}})
	h.require(t, h.manager.handleMessage(h.sourceID, h.sourceKey.PubKey(), frame) == nil, "ship_ingress", "ingress returned an error")
	stored := 0
	var floor envelope.EgressFloor
	h.directory.ForEachSHIPWithOrigin(func(identity, _, _, _, _ string, itemFloor envelope.EgressFloor) bool {
		if identity == h.sourceID {
			stored++
			floor = itemFloor
		}
		return true
	})
	if h.topology.unlisted || h.topology.sourceClass {
		h.require(t, stored == 0, "ship_storage", "class or unlisted entry was stored")
	} else {
		h.require(t, stored == 1 && floor == origin.Floor, "ship_storage", "stored=%d floor=%d want floor=%d", stored, floor, origin.Floor)
	}
	sent := h.drainTypes()[MsgSHIPSync] > 0
	if h.topology.unlisted || h.topology.sourceClass || h.topology.destinationClass || h.topology.protected && h.topology.publicDestination {
		h.require(t, !sent, "ship", "ineligible SHIP entry was sent")
	} else if !h.topology.protected {
		h.require(t, sent, "ship", "eligible public SHIP entry was not sent")
	}
	if h.topology.protected && !h.topology.sourceClass && !h.topology.unlisted {
		h.withOpenEgress(func() {
			selected := h.manager.selectSHIPForDestination(h.manager.allSHIPEgressEntries(false), h.destination.identity)
			h.require(t, len(selected) == 0, "ship", "stored protected SHIP entry selected after reopening")
		})
	}
}

func (h *generatedFamilyHarness) runMessagebox(t *testing.T, origin envelope.Origin) {
	_, sender := newID(t)
	message := sampleMsg(sender, h.destination.identity)
	message.MessageID = fmt.Sprintf("generated-%x-%d", h.seed, h.caseNumber)
	forward := originAttest(t, h.sourceKey, message)
	frame, _ := Encode(MsgForward, forward)
	h.require(t, h.manager.handleMessage(h.sourceID, h.sourceKey.PubKey(), frame) == nil, "messagebox_ingress", "ingress returned an error")
	stored, err := h.messages.List(h.destination.identity, message.MessageBox)
	if h.topology.sourceClass {
		h.require(t, err == nil && len(stored) == 0, "messagebox_storage", "class ingress stored=%+v err=%v", stored, err)
	} else {
		h.require(t, err == nil && len(stored) == 1 && stored[0].EgressFloor == origin.Floor, "messagebox_storage", "stored=%+v err=%v want floor=%d", stored, err, origin.Floor)
	}
	sent := h.drainTypes()[MsgForward] > 0
	if h.topology.sourceClass || h.topology.destinationClass || h.topology.protected && h.topology.publicDestination {
		h.require(t, !sent, "messagebox", "protected message reached an ineligible destination")
	} else if !h.topology.protected {
		h.require(t, sent, "messagebox", "eligible public message was not sent")
	}
	if h.topology.protected && !h.topology.sourceClass && len(stored) == 1 {
		h.withOpenEgress(func() {
			payload, _ := Encode(MsgForward, forward)
			sent := h.manager.sendPayloadToTargetsWithFloor(payload, []peerSendTarget{h.destination}, sendMessage, stored[0].EgressFloor)
			h.require(t, sent == 0, "messagebox", "stored protected message sent after reopening")
			h.drainTypes()
		})
	}
}

func (h *generatedFamilyHarness) runTxRelay(t *testing.T, origin envelope.Origin) {
	txid := fmt.Sprintf("%064x", h.caseNumber+1)
	raw, _ := json.Marshal(TxResponsePayload{TxID: txid, RawHex: "00ff"})
	h.require(t, h.manager.onTxResponse(h.sourceID, raw) == nil, "tx_ingress", "ingress returned an error")
	_, floor, ok := h.mempool.GetWithFloor(txid)
	h.require(t, ok && floor == origin.Floor, "tx_storage", "stored=%t floor=%d want=%d", ok, floor, origin.Floor)
	sent := h.drainTypes()[MsgTxAnnounce] > 0
	if h.topology.destinationClass || h.topology.protected && h.topology.publicDestination {
		h.require(t, !sent, "tx_relay", "protected transaction reached an ineligible destination")
	} else if !h.topology.protected {
		h.require(t, sent, "tx_relay", "eligible public transaction was not sent")
	}
	if h.topology.protected && !h.topology.sourceClass {
		h.withOpenEgress(func() {
			h.drainTypes()
			h.manager.AnnounceTx(txid, 2, h.sourceID, floor)
			h.require(t, h.drainTypes()[MsgTxAnnounce] == 0, "tx_relay", "stored protected transaction sent after reopening")
		})
	}
}

func (h *generatedFamilyHarness) runPEX(t *testing.T) {
	heartbeat := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://peer.example/mesh"}`, TTL: 300, Timestamp: time.Now().Unix()}
	heartbeat.Sign(h.sourceKey)
	raw, _ := heartbeat.Marshal()
	frame, _ := Encode(MsgData, json.RawMessage(raw))
	h.require(t, h.manager.handleMessage(h.sourceID, h.sourceKey.PubKey(), frame) == nil, "pex_ingress", "heartbeat ingress returned an error")
	if h.topology.unlisted {
		// Exercise the PEX export guard independently of the earlier heartbeat
		// ingress guard so either privacy layer is mutation-sensitive.
		h.manager.observePeerAdvert(heartbeat, envelope.EgressPublicOK)
	}
	_, stored := h.manager.pex.candidates[h.sourceID]
	if h.topology.unlisted || h.topology.protected && !h.topology.closed && !h.topology.allowed {
		h.require(t, !stored, "pex", "protected or unlisted candidate was exported")
	} else if !h.topology.protected {
		h.require(t, stored, "pex", "eligible public candidate was not retained")
	}
	h.drainTypes()
}

func (h *generatedFamilyHarness) runACME(t *testing.T) {
	ingested := false
	h.manager.SetACMEChallengeHook(func(sender, key string, value []byte, _ time.Time) {
		ingested = sender == h.sourceID && key == "received" && string(value) == "value"
	})
	frame, _ := Encode(MsgACMEChallenge, ACMEChallengePayload{Key: "received", Value: []byte("value"), Expires: time.Now().Add(time.Minute).Unix()})
	h.require(t, h.manager.handleMessage(h.sourceID, h.sourceKey.PubKey(), frame) == nil, "acme_ingress", "real inbound handler returned an error")
	h.require(t, ingested != h.topology.sourceClass, "acme_ingress", "class gate result=%t", ingested)
	h.require(t, h.drainTypes()[MsgACMEChallenge] == 0, "acme_ingress", "received entry was automatically relayed")
	h.manager.peers[h.sourceID].admitted = false
	sent := h.manager.BroadcastACMEChallenge("local", []byte("value"), time.Now().Add(time.Minute))
	want := 0
	if h.topology.allowed && !h.topology.destinationClass {
		want = 1
	}
	h.require(t, sent == want, "acme", "sent=%d want=%d", sent, want)
	h.drainTypes()
}
