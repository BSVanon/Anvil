package gossip

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/withheld"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// sendPath names every application-data family with an outbound mesh gate.
// Control frames (handshake, interests, catch-up requests and keepalives) do
// not use this list because they are the only frames allowed to class peers.
type sendPath string

const (
	sendEnvelope        sendPath = "envelope"
	sendHeartbeat       sendPath = "heartbeat"
	sendCatchUpResponse sendPath = "catch_up_response"
	sendSHIP            sendPath = "ship"
	sendSlash           sendPath = "slash"
	sendMessage         sendPath = "message"
	sendHomeRecord      sendPath = "home_record"
	sendACME            sendPath = "acme"
	sendTransaction     sendPath = "transaction"
)

var allApplicationSendPaths = []sendPath{
	sendEnvelope,
	sendHeartbeat,
	sendCatchUpResponse,
	sendSHIP,
	sendSlash,
	sendMessage,
	sendHomeRecord,
	sendACME,
	sendTransaction,
}

var errClassPeerReceiveOnly = errors.New("class peer is receive-only")
var errUnknownControlFrame = errors.New("unknown control frame")

// isClassPeer is the single class-membership predicate. Every application
// send gate calls allowPeerSend, which delegates membership here.
func (m *Manager) isClassPeer(identity string) bool {
	if m == nil || m.classes == nil {
		return false
	}
	_, ok := m.classes.classFor(identity)
	return ok
}

func (m *Manager) allowPeerSend(identity string, path sendPath) bool {
	return !m.isClassPeer(identity) || allowClassEnvelopePath(path)
}

func allowClassEnvelopePath(path sendPath) bool {
	return path == sendEnvelope || path == sendHeartbeat || path == sendCatchUpResponse
}

type envelopeDestination uint8

const (
	destinationMember envelopeDestination = iota
	destinationPrivateClass
	destinationPublicClass
	destinationOpen
)

// allowEnvelopeEgress is the complete envelope decision: the stored floor,
// destination category, current destination class policy, and envelope topic.
func allowEnvelopeEgress(floor envelope.EgressFloor, destination envelopeDestination, class *classRuntime, topic string) bool {
	if class != nil && !classMaySendTopic(class, topic) {
		return false
	}
	if floor == envelope.EgressPublicOK {
		return true
	}
	return destination == destinationMember || destination == destinationPrivateClass
}

// allowNonEnvelopeEgress is the complete provenance decision for application
// families that remain unavailable to class peers. Existing per-path gates are
// applied separately; this function only answers whether the item's stored
// floor is compatible with the destination.
func allowNonEnvelopeEgress(floor envelope.EgressFloor, destination envelopeDestination) bool {
	return floor == envelope.EgressPublicOK || destination == destinationMember
}

func (m *Manager) allowNonEnvelopePeerSend(identity string, path sendPath, floor envelope.EgressFloor) bool {
	destination, _ := m.destinationForPeer(identity)
	return m.allowPeerSend(identity, path) && allowNonEnvelopeEgress(floor, destination)
}

func (m *Manager) allowNonEnvelopeItemSend(identity string, path sendPath, floor envelope.EgressFloor) bool {
	allowed := m.allowNonEnvelopePeerSend(identity, path, floor)
	if !allowed {
		recordNonEnvelopeWithheld(path)
	}
	return allowed
}

func recordNonEnvelopeWithheld(path sendPath) {
	switch path {
	case sendSHIP:
		withheld.Increment(withheld.SHIP)
	case sendMessage:
		withheld.Increment(withheld.Messagebox)
	case sendTransaction:
		withheld.Increment(withheld.TxRelay)
	case sendACME:
		withheld.Increment(withheld.ACME)
	}
}

func (m *Manager) originForPeer(identity string) envelope.Origin {
	// In a closed mesh every admitted ingress is protected, including a class
	// peer. This deliberately precedes the class exposure snapshot.
	if m.allowlist != nil && (m.allowlist.enabled() || m.allowlist.isMember(identity)) {
		return envelope.MemberOrigin()
	}
	if class, ok := m.classForIdentity(identity); ok {
		return envelope.ClassOrigin(class.classID(), class.isPublic())
	}
	return envelope.OpenOrigin()
}

func (m *Manager) destinationForPeer(identity string) (envelopeDestination, *classRuntime) {
	// A public class remains a public egress even when admitted alongside a
	// closed mesh; otherwise protected data could leave through that class.
	if class, ok := m.classForIdentity(identity); ok {
		if class.isPublic() {
			return destinationPublicClass, class
		}
		return destinationPrivateClass, class
	}
	if m.allowlist != nil && (m.allowlist.enabled() || m.allowlist.isMember(identity)) {
		return destinationMember, nil
	}
	return destinationOpen, nil
}

// sendApplication is the sole network write for application frames.
func (m *Manager) sendApplication(identity string, path sendPath, peer *auth.Peer, identityPK *ec.PublicKey, payload []byte, contexts ...context.Context) error {
	if !m.allowPeerSend(identity, path) {
		return errClassPeerReceiveOnly
	}
	if !m.peerNetworkKnown(identity) {
		return errPeerNetworkUnknown
	}
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.applicationWriteHook != nil {
		m.applicationWriteHook(identity, path, payload)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return peer.ToPeer(ctx, payload, identityPK, 5000)
}

type controlFrame interface {
	encodeControl() ([]byte, error)
}

type interestControl TopicsPayload

func (frame interestControl) encodeControl() ([]byte, error) {
	return Encode(MsgTopics, TopicsPayload(frame))
}

type dataRequestControl DataRequestPayload

func (frame dataRequestControl) encodeControl() ([]byte, error) {
	return Encode(MsgDataRequest, DataRequestPayload(frame))
}

// sendControl is the sole network write for post-handshake control frames.
// Its concrete-type switch admits only interests and data requests.
func (m *Manager) sendControl(peer *auth.Peer, identityPK *ec.PublicKey, frame controlFrame) error {
	var (
		payload []byte
		err     error
	)
	switch frame := frame.(type) {
	case interestControl:
		payload, err = frame.encodeControl()
	case dataRequestControl:
		payload, err = frame.encodeControl()
	default:
		return errUnknownControlFrame
	}
	if err != nil {
		return err
	}
	return peer.ToPeer(context.Background(), payload, identityPK, 5000)
}

func (m *Manager) takeClassApplicationFrame(identity string) bool {
	return m.classes == nil || m.classes.takeFrame(identity)
}

func (m *Manager) refundClassApplicationFrame(identity string) {
	if m.classes != nil {
		m.classes.refundFrame(identity)
	}
}

func (m *Manager) classTopicAllowed(identity, topic string) bool {
	return m.classes == nil || m.classes.topicAllowed(identity, topic)
}

func (m *Manager) recordClassAccepted(identity string) {
	if m.classes != nil {
		m.classes.recordAccepted(identity)
	}
}

func (m *Manager) recordClassOffTopic(identity string) {
	if m.classes != nil {
		m.classes.recordOffTopic(identity)
	}
}

func (m *Manager) allowClassReceive(identity string, messageType MessageType) bool {
	if !m.isClassPeer(identity) {
		return true
	}
	switch messageType {
	case MsgData, MsgDataResponse, MsgTopics, MsgDataRequest:
		return true
	default:
		return false
	}
}

func classApplicationMessage(messageType MessageType) bool {
	switch messageType {
	case MsgTopics, MsgDataRequest:
		return false
	default:
		return true
	}
}

func classCatchUpKey(identity, topic string) string {
	return strings.ToLower(identity) + "\x00" + topic
}

func (m *Manager) catchUpRoundKey(identity, topic string) string {
	if m.isClassPeer(identity) {
		return classCatchUpKey(identity, topic)
	}
	return identity + ":" + topic
}

func (m *Manager) noteClassCatchUpRequest(identity, topic string) {
	if !m.isClassPeer(identity) {
		return
	}
	m.mu.Lock()
	m.classCatchUp[classCatchUpKey(identity, topic)] = struct{}{}
	m.mu.Unlock()
}

func (m *Manager) classCatchUpWasRequested(identity, topic string) bool {
	if !m.isClassPeer(identity) {
		return true
	}
	m.mu.RLock()
	_, ok := m.classCatchUp[classCatchUpKey(identity, topic)]
	m.mu.RUnlock()
	return ok
}

func (m *Manager) clearClassPeerState(identity string) {
	if m.classes == nil {
		return
	}
	m.classes.clearPeer(identity)
	prefix := strings.ToLower(identity) + "\x00"
	m.mu.Lock()
	for key := range m.classCatchUp {
		if strings.HasPrefix(key, prefix) {
			delete(m.classCatchUp, key)
			delete(m.catchUpRounds, key)
		}
	}
	m.mu.Unlock()
}

// forwardToInterested sends an envelope to peers whose declared interests
// match the topic, subject to the class send policy.
func (m *Manager) forwardToInterested(senderPK string, topic string, rawEnvelope json.RawMessage, floor envelope.EgressFloor) {
	m.forwardToInterestedSet(senderPK, topic, rawEnvelope, floor, false, sendEnvelope)
}

func (m *Manager) forwardToInterestedSet(senderPK string, topic string, rawEnvelope json.RawMessage, floor envelope.EgressFloor, membersOnly bool, path sendPath) {
	if path == sendEnvelope && topic == "mesh:heartbeat" {
		if m.Unlisted() {
			membersOnly = true
		}
		m.presenceMu.RLock()
		env, err := envelope.UnmarshalEnvelope(rawEnvelope)
		refused := err != nil || m.refusesPresenceEnvelope(env)
		m.presenceMu.RUnlock()
		if refused {
			return
		}
	}
	encoded, err := Encode(MsgData, rawEnvelope)
	if err != nil {
		return
	}
	m.mu.RLock()
	peers := make([]admittedSendPeer, 0, len(m.peers))
	protectedPeers := map[string]bool{}
	for identity, peer := range m.peers {
		if identity == senderPK || !admittedPrimaryLocked(identity, peer) || membersOnly && !m.allowlist.isMember(identity) {
			continue
		}
		interested := false
		for _, prefix := range m.interests[identity] {
			if strings.HasPrefix(topic, prefix) {
				interested = true
				break
			}
		}
		if !interested {
			continue
		}
		destination, class := m.destinationForPeer(identity)
		if !allowEnvelopeEgress(floor, destination, class, topic) {
			withheld.Increment(withheld.EnvelopePush)
			continue
		}
		peers = append(peers, admittedSendPeer{identity: identity, peer: peer.Peer, identityPK: peer.IdentityPK, transport: peer.transport})
		if destination == destinationPrivateClass || destination == destinationMember {
			protectedPeers[identity] = true
		}
	}
	m.mu.RUnlock()
	var reachedPublic, reachedProtected bool
	for _, peer := range peers {
		if !m.allowPeerSend(peer.identity, path) {
			continue
		}
		if peer.transport != nil && peer.transport.Backlogged() {
			m.IncrSendDropped()
			continue
		}
		sent := m.sendApplication(peer.identity, path, peer.peer, peer.identityPK, encoded) == nil
		m.IncrSent()
		if sent {
			if protectedPeers[peer.identity] {
				reachedProtected = true
			} else {
				reachedPublic = true
			}
		}
	}
	countRelayedEnvelope(path, topic, reachedPublic, reachedProtected)
}
