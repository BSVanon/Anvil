package gossip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type messageQuotaDropState struct {
	mu       sync.Mutex
	dropped  int
	lastWarn time.Time
}

var messageQuotaDrops sync.Map

type forwardSeenOwner struct{}

// MsgForwardPayload carries a point-to-point message for cross-node delivery.
//
// Sender attestation (canonical BRC-33 model): under canonical MessageBox the
// SERVER establishes the sender from BRC-31 auth at submission and vouches for
// it (message-box-server sendMessage.ts: `sender = req.auth.identityKey`); there
// is no per-message end-to-end signature. Anvil mirrors that across its mesh: the
// origin node — which authenticated the sender via BRC-31 — sets OriginNode to
// its own identity and signs the forward with its node key over a digest that
// binds OriginNode + the attested Sender + content. Receivers verify against
// OriginNode and trust its sender attestation (the same inter-server trust
// BRC-34 federation relies on). msg.Sender is therefore the real user identity,
// not the relay.
//
// TRUST ASSUMPTION (important — not end-to-end authenticity): this proves only
// that *some* mesh peer with a valid OriginNode signature vouched for msg.Sender.
// Any authenticated mesh peer can attest an arbitrary Sender; a receiving node
// trusts its federation peers' attestations. This is intentionally weaker than
// direct BRC-31 user auth (same node) and weaker than BRC-34 overlay-routed
// host-to-host delivery. Do NOT treat a cross-node forwarded Sender as proof of
// cross-operator user identity; authoritative cross-node sender semantics await
// BRC-34 overlay-routed forwarding (tracked follow-up).
type MsgForwardPayload struct {
	Message     messaging.Message    `json:"message"`
	Signature   string               `json:"signature"`            // DER hex over messageForwardDigest(msg, originNode)
	OriginNode  string               `json:"originNode,omitempty"` // node that authenticated the sender + signed (empty = legacy pre-v3.2.0)
	EgressFloor envelope.EgressFloor `json:"egressFloor,omitempty"`
	// ClientID marks a message ID the sending client chose (the canonical
	// nested send body), not one this origin node derived. Such an ID has no
	// derivation to check, so the v2 binding check is skipped for it. The
	// signature still covers the ID itself.
	ClientID bool `json:"clientId,omitempty"`
}

// verifyForwardSignature validates a forwarded message. v3.2.0+ payloads carry
// OriginNode: the signature is the origin node's, verified against the OriginNode
// key over a digest that binds OriginNode + Sender + content (so an intermediate
// relay cannot alter the attested sender without invalidating the signature).
// Legacy payloads (no OriginNode) keep the pre-v3.2.0 contract: the sender signed,
// verified against msg.Sender.
func verifyForwardSignature(fwd *MsgForwardPayload) bool {
	if fwd == nil || fwd.Signature == "" {
		return false
	}
	sigBytes, err := hex.DecodeString(fwd.Signature)
	if err != nil {
		return false
	}
	sig, err := ec.FromDER(sigBytes)
	if err != nil {
		return false
	}
	msg := &fwd.Message
	if fwd.OriginNode != "" {
		pub, err := pubKeyFromHex(fwd.OriginNode)
		if err != nil {
			return false
		}
		digest := messageForwardDigest(msg, fwd.OriginNode)
		return sig.Verify(digest[:], pub)
	}
	// Legacy: sender-signed.
	if msg.Sender == "" {
		return false
	}
	pub, err := pubKeyFromHex(msg.Sender)
	if err != nil {
		return false
	}
	digest := messageDigest(msg)
	return sig.Verify(digest[:], pub)
}

func pubKeyFromHex(h string) (*ec.PublicKey, error) {
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, err
	}
	return ec.PublicKeyFromBytes(b)
}

func isCompressedKeyHex(value string) bool {
	if len(value) != 66 || (value[0] != '0') || (value[1] != '2' && value[1] != '3') {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// messageDigest is the legacy (pre-v3.2.0) content digest: sender signs this.
func messageDigest(msg *messaging.Message) [32]byte {
	canonical := msg.MessageID + "\n" +
		msg.Recipient + "\n" +
		msg.MessageBox + "\n" +
		msg.Body + "\n" +
		fmt.Sprintf("%d", msg.Timestamp)
	return sha256.Sum256([]byte(canonical))
}

// messageForwardDigest binds the attesting origin node AND the attested sender to
// the message content, so a relay can neither forge the origin attestation nor
// swap the claimed sender without breaking the origin node's signature.
func messageForwardDigest(msg *messaging.Message, originNode string) [32]byte {
	canonical := originNode + "\n" +
		msg.Sender + "\n" +
		msg.MessageID + "\n" +
		msg.Recipient + "\n" +
		msg.MessageBox + "\n" +
		msg.Body + "\n" +
		fmt.Sprintf("%d", msg.Timestamp)
	return sha256.Sum256([]byte(canonical))
}

// ForwardMessage sends a locally-sent message to peers for cross-node
// delivery, attesting the BRC-31-authenticated sender with this node's
// identity (origin-node attestation, per the canonical
// server-vouches-for-sender model). msg.Sender carries the real user
// identity; this node signs the forward so peers can verify the
// attestation.
//
// This is the "API send" half of
// the store/relay table. The caller (handlers_messaging.go) must resolve
// the recipient's Home state FIRST and skip calling ForwardMessage
// entirely when it is Home — a message already stored at its recipient's
// home node needs no flood. ForwardMessage itself does not re-check this
// node's Home state. Its selector uses authenticated peers and forward_peers;
// a private claim also requires negotiated support and acknowledgement of that
// claim version, preferring ready named homes over the ready fallback set.
//
// Returns how many peers it actually sent to (ToPeer returning no
// error), not merely how many it attempted — the caller needs the real
// count to decide whether a message that wasn't stored anywhere was
// also never sent anywhere, the condition that must not come back 200.
func (m *Manager) ForwardMessage(msg *messaging.Message) int {
	if msg == nil {
		return 0
	}
	fwd := m.signedForwardPayload(msg)
	payload, err := Encode(MsgForward, fwd)
	if err != nil {
		m.logger.Warn("failed to encode message forward", "error_class", netguard.ErrorClass(err))
		return 0
	}
	var homes []string
	if policy := m.messagingPolicySnapshot(); policy.PrivateHomes != nil {
		if claim, ok, claimErr := policy.PrivateHomes.Current(msg.Recipient); claimErr == nil && ok && containsHome(claim.Homes, m.ownIdentity()) {
			homes = claim.Homes
			m.markHomeOwed(msg.Recipient, homes, fwd.EgressFloor)
		}
	}
	targets := m.selectedForwardPeers(msg.Recipient, "")
	return m.sendPayloadToTargetsWithFloorReport(payload, targets, sendMessage, fwd.EgressFloor, func(peer string) {
		if containsHome(homes, peer) {
			m.markHomePeerOwed(msg.Recipient, peer, fwd.EgressFloor)
		}
	})
}

// ForwardTargetCount is how many peers a forward of a message for recipient
// would go to right now, so a caller can refuse a send that has nowhere to go
// before it stores anything.
func (m *Manager) ForwardTargetCount(recipient string) int {
	return len(m.selectedForwardPeers(strings.ToLower(recipient), ""))
}

func (m *Manager) signedForwardPayload(msg *messaging.Message) MsgForwardPayload {
	// This node authenticated the sender (BRC-31) and attests it: OriginNode is
	// our identity, and we sign over (OriginNode + Sender + content).
	var sigHex, originNode string
	if m.identityKey != nil {
		originNode = hex.EncodeToString(m.identityKey.PubKey().Compressed())
		digest := messageForwardDigest(msg, originNode)
		sig, err := m.identityKey.Sign(digest[:])
		if err != nil {
			m.logger.Warn("failed to sign message for forwarding", "error_class", netguard.ErrorClass(err))
		} else {
			sigHex = hex.EncodeToString(sig.Serialize())
		}
	}
	return MsgForwardPayload{
		Message:     *msg,
		Signature:   sigHex,
		OriginNode:  originNode,
		ClientID:    originNode != "" && !messaging.VerifyMessageID(msg, originNode),
		EgressFloor: m.localHomeFloor(),
	}
}

// onMsgForward handles an incoming forwarded message from a peer,
// verifying its signature before accepting.
//
// This is the "Forward received" half of the store/relay table (handlers_msg_policy.go's
// deliverForward): Home stores at ttl_seconds and relays only when the
// recipient also advertises a host that isn't this node; Unadvertised or
// Elsewhere stores a forward_copy_ttl-bounded copy (or nothing, when
// forward_copy_ttl is 0) and always relays. A relay of a message this
// node did not just store is bounded by the manager-wide
// allowUnstoredRelay budget, on top of the per-peer bucket already
// checked at entry (allowPeerMessage, below).
func (m *Manager) onMsgForward(senderPKHex string, raw json.RawMessage) error {
	// Forwards deliberately share the per-peer gossip bucket with envelopes.
	if !m.allowPeerMessage(senderPKHex) {
		m.logger.Debug("peer rate-limited, dropping message forward", "peer", truncate(senderPKHex))
		return nil
	}
	var fwd MsgForwardPayload
	if err := json.Unmarshal(raw, &fwd); err != nil {
		return nil
	}

	msg := &fwd.Message
	if err := messaging.ValidateForwardMessage(msg); err != nil {
		m.logger.Debug("forwarded message rejected: invalid shape", "error_class", netguard.ErrorClass(err))
		return nil
	}
	if fwd.OriginNode != "" && !isCompressedKeyHex(fwd.OriginNode) {
		m.logger.Debug("forwarded message rejected: invalid origin node")
		return nil
	}

	// Check for an already-authenticated duplicate, but do not mark this ID yet.
	// Invalid forwards must never be able to suppress a later legitimate one.
	dedup := msgDedupKey(msg, fwd.OriginNode)
	m.seenMu.Lock()
	if _, seen := m.msgSeen[dedup]; seen {
		m.seenMu.Unlock()
		m.IncrDuplicateArrival()
		return nil
	}
	m.seenMu.Unlock()

	// Require and verify the forward signature. v3.2.0+ forwards are signed by
	// the origin node attesting the BRC-31 sender (verified against OriginNode);
	// legacy forwards are sender-signed (verified against msg.Sender). Reject
	// unsigned/invalid forwards to prevent sender-identity forgery.
	if fwd.Signature == "" {
		m.logger.Debug("forwarded message rejected: no signature")
		return nil
	}
	if !verifyForwardSignature(&fwd) {
		m.logger.Warn("forwarded message signature invalid")
		return nil
	}
	if !fwd.ClientID && messaging.IsV2MessageID(msg.MessageID) && !messaging.VerifyMessageID(msg, fwd.OriginNode) {
		m.logger.Warn("forwarded message ID binding invalid")
		return nil
	}

	// Mark seen only after both the unchanged forward signature and the v2 ID
	// binding have verified. Re-check while holding the lock for concurrent peers.
	m.seenMu.Lock()
	if _, seen := m.msgSeen[dedup]; seen {
		m.seenMu.Unlock()
		m.IncrDuplicateArrival()
		return nil
	}
	if m.seenOwners == nil {
		m.seenOwners = make(map[string]*forwardSeenOwner)
	}
	if len(m.msgSeen) >= m.maxSeen {
		m.evictMsgSeenLocked(dedup)
	}
	m.msgSeen[dedup] = struct{}{}
	seenOwner := &forwardSeenOwner{}
	m.seenOwners[dedup] = seenOwner
	m.seenMu.Unlock()

	// No store at all (a relay-only node) still forwards, past the
	// per-peer entry bound already checked above, but now ALSO through
	// the same manager-wide allowUnstoredRelay budget a node with a
	// store applies via deliverForward's quota/non-home branches:
	// a prior version relayed every forward unconditionally, so a
	// relay-only node's only cap on an unstored flood was the per-peer
	// bucket, not the shared budget every other unstored-relay path
	// respects. In practice every production node calls SetMsgStore, so
	// this branch is unreachable there — this closes it regardless. A
	// node WITH a store applies the "Forward received" table via
	// deliverForward (handlers_msg_policy.go).
	floor := mergeHomeFloor(fwd.EgressFloor, m.originForPeer(senderPKHex).Floor)
	fwd.EgressFloor = floor
	relay := m.msgStore == nil && m.allowUnstoredRelay()
	clearSeen := false
	if m.msgStore != nil {
		attestedBy := "sender"
		if fwd.OriginNode != "" {
			attestedBy = strings.ToLower(fwd.OriginNode)
			// Our own message coming back around the mesh takes the slot a
			// send made here took.
			if m.identityKey != nil && attestedBy == hex.EncodeToString(m.identityKey.PubKey().Compressed()) {
				attestedBy = "local"
			}
		}
		outcome := m.deliverForward(msg, attestedBy, floor)
		relay = outcome.relay
		clearSeen = outcome.clearSeen
	}
	m.finishForwardSeen(dedup, seenOwner, clearSeen)

	if relay {
		m.relayMessageForward(senderPKHex, fwd, floor)
	}

	return nil
}

// msgDedupKey keys the forward-seen table by the inbox slot (recipient,
// origin node, sender, ID) plus the signed timestamp. A forward from one
// origin therefore can never suppress another origin's message, and a fresh
// send of an acknowledged ID (a new timestamp) is not mistaken for a replay.
func msgDedupKey(msg *messaging.Message, originNode string) string {
	return "msg:" + strings.ToLower(msg.Recipient) + ":" + strings.ToLower(originNode) + ":" +
		strings.ToLower(msg.Sender) + ":" + msg.MessageID + ":" + strconv.FormatInt(msg.Timestamp, 10)
}

func (m *Manager) finishForwardSeen(dedup string, owner *forwardSeenOwner, clearSeen bool) {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	if m.seenOwners[dedup] != owner {
		return
	}
	if clearSeen {
		delete(m.msgSeen, dedup)
	}
	delete(m.seenOwners, dedup)
	if len(m.msgSeen) > m.maxSeen {
		m.evictMsgSeenLocked(dedup)
	}
}

// evictMsgSeenLocked amortizes msgSeen eviction while preserving in-flight forwards.
// The caller must hold seenMu.
func (m *Manager) evictMsgSeenLocked(keep string) {
	for key := range m.msgSeen {
		if len(m.msgSeen) <= m.maxSeen/2 {
			return
		}
		if key == keep || m.seenOwners[key] != nil {
			continue
		}
		delete(m.msgSeen, key)
		m.IncrDedupEviction()
	}
}

func (m *Manager) logMessageQuotaDrop(err error) {
	reason := "node_store_full"
	switch {
	case errors.Is(err, messaging.ErrPairQuota):
		reason = "sender_quota"
	case errors.Is(err, messaging.ErrInboxQuota):
		reason = "inbox_quota"
	}
	key := fmt.Sprintf("%p:%s", m, reason)
	value, _ := messageQuotaDrops.LoadOrStore(key, &messageQuotaDropState{})
	state := value.(*messageQuotaDropState)
	state.mu.Lock()
	defer state.mu.Unlock()
	state.dropped++
	now := time.Now()
	if !state.lastWarn.IsZero() && now.Sub(state.lastWarn) < time.Minute {
		return
	}
	m.logger.Warn("forwarded message dropped by storage quota", "reason", reason, "dropped", state.dropped)
	state.dropped = 0
	state.lastWarn = now
}

// SetMsgStore sets the message store for forwarded message delivery.
func (m *Manager) SetMsgStore(s *messaging.Store) {
	m.msgStore = s
}
