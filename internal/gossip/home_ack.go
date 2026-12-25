package gossip

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// BroadcastHomeAck clears acknowledged messages on the recipient's other homes.
// ids are the acknowledgement entries the local acknowledge wrote (see
// messaging.Store.AcknowledgeEntries). They remain as local persistent
// tombstones and are replayed during reconnect anti-entropy if this immediate
// send fails.
func (m *Manager) BroadcastHomeAck(recipient string, ids []string) {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || len(ids) == 0 || len(ids) > maxHomeAckIDs {
		return
	}
	route, err := policy.PrivateHomes.RoutingHomesWithFloor(recipient)
	if err != nil || !containsHome(route.Homes, m.ownIdentity()) {
		return
	}
	if err := m.msgStore.ProtectAcknowledgementEntries(recipient, ids, route.Homes, route.EgressFloor, m.ownIdentity()); err != nil {
		return
	}
	m.markHomeOwed(recipient, route.Homes, route.EgressFloor)
	homes := make(map[string]struct{}, len(route.Homes))
	for _, home := range route.Homes {
		if home != m.ownIdentity() {
			homes[home] = struct{}{}
		}
	}
	current := m.homeAckPeersByVersion(homes)
	if len(current) == 0 {
		return
	}
	payload, err := Encode(MsgHomeAck, HomeAckPayload{
		Recipient: recipient, MessageIDs: ids, Homes: route.Homes, EgressFloor: route.EgressFloor,
	})
	if err != nil || len(payload) > maxHomeAckPayload {
		return
	}
	m.sendHomeControlToAllowedPeers(payload, "", current, route.EgressFloor, func(peer string) {
		m.markHomePeerOwed(recipient, peer, route.EgressFloor)
	})
}

// homeAckPeersByVersion picks the co-homes that are sent acknowledgement
// entries. A home on protocol version 1 (older than copy-aware
// acknowledgements) cannot apply the entries: it keeps each as a junk ID and
// would take a bare ID as the acknowledgement of every copy of it, so it gets
// none, and a message acknowledged elsewhere stays visible there until it
// expires. A connected home whose HomeStatus has not arrived yet gets nothing
// now: its status starts one more catch-up, which replays the stored
// tombstones if its version applies them, and if the connection closes first
// the home is recorded as owed (markHomeAcksOwedTo). Any other home,
// including one not connected, gets the entries.
func (m *Manager) homeAckPeersByVersion(homes map[string]struct{}) map[string]struct{} {
	current := make(map[string]struct{}, len(homes))
	for identity := range homes {
		if m.homeAckVersion(identity, true) >= privateHomeCopyAckVersion {
			current[identity] = struct{}{}
		}
	}
	return current
}

// homeAckVersion is the home protocol version whose acknowledgement entries
// identity is sent: 0 for a connected home whose HomeStatus has not arrived
// (with owed set, flagged so that status starts one more catch-up), its
// advertised version once known, and the current version for a home not
// connected now.
func (m *Manager) homeAckVersion(identity string, owed bool) int {
	identity = strings.ToLower(identity)
	m.mu.Lock()
	defer m.mu.Unlock()
	peer := m.peers[identity]
	if peer == nil || !admittedPrimaryLocked(identity, peer) {
		return privateHomeCopyAckVersion
	}
	if peer.privateHomeVersion == 0 && owed {
		peer.privateHomeStatusOwed = true
	}
	return peer.privateHomeVersion
}

// markHomeAcksOwedTo records peer as owed in homeOwed for every recipient
// whose stored acknowledgements are routed to it, as a failed send records
// it. A connection flagged status-owed (homeAckVersion) that closes before its
// HomeStatus is processed calls it: the acknowledgements held back for that
// status would otherwise wait for another catch-up, and the redial now
// carries them.
func (m *Manager) markHomeAcksOwedTo(peer string) {
	if m.msgStore == nil {
		return
	}
	peer = strings.ToLower(peer)
	_ = m.msgStore.ForEachProtectedAcknowledgementRoute(func(owner string, route messaging.AcknowledgementRoute) error {
		if containsHome(route.Homes, peer) {
			m.markHomePeerOwed(owner, peer, route.EgressFloor)
		}
		return nil
	})
}

// errAckPageFound stops a page walk at its first page.
var errAckPageFound = errors.New("acknowledgement page found")

func (m *Manager) onHomeAck(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || !m.homeControlSenderAllowed(policy, sender) || len(raw) > maxHomeAckPayload {
		return nil
	}
	var ack HomeAckPayload
	if json.Unmarshal(raw, &ack) != nil || len(ack.MessageIDs) == 0 || len(ack.MessageIDs) > maxHomeAckIDs {
		return nil
	}
	if !m.allowHomeControl(sender, len(ack.MessageIDs)) {
		m.logHomeDrop(sender, "private home control rate limited")
		return nil
	}
	if ack.EgressFloor != 0 && ack.EgressFloor != envelope.EgressPublicOK && ack.EgressFloor != envelope.EgressMembersOnly {
		return nil
	}
	ack.EgressFloor = mergeHomeFloor(ack.EgressFloor, m.originForPeer(sender).Floor)
	if ack.Recipient != strings.ToLower(ack.Recipient) || !isCompressedKeyHex(ack.Recipient) {
		return nil
	}
	for _, id := range ack.MessageIDs {
		if !messaging.ValidAckEntry(id) {
			return nil
		}
	}
	route, err := policy.PrivateHomes.RoutingHomesWithFloor(ack.Recipient)
	if err != nil {
		return nil
	}
	// Homes is retained on the wire for compatibility, but it is untrusted.
	// Only owner-signed record history in the private-home route can select an
	// acknowledgement destination.
	targets, valid := unionAckTargets(route.Homes, nil)
	if !valid || !containsHome(targets, sender) || !containsHome(targets, m.ownIdentity()) {
		return nil
	}
	ack.EgressFloor = mergeHomeFloor(ack.EgressFloor, route.EgressFloor)
	if m.msgStore != nil {
		if _, err := m.msgStore.ApplyAcknowledgementEntries(ack.Recipient, ack.MessageIDs, m.ownIdentity()); err == nil {
			if protectErr := m.msgStore.ProtectAcknowledgementEntries(
				ack.Recipient, ack.MessageIDs, targets, ack.EgressFloor, m.ownIdentity(),
			); protectErr == nil {
				m.markHomeOwed(ack.Recipient, targets, ack.EgressFloor)
			}
		}
	}
	return nil
}

func unionAckTargets(first, second []string) ([]string, bool) {
	unique := make(map[string]struct{}, len(first)+len(second))
	for _, homes := range [][]string{first, second} {
		for _, home := range homes {
			if home != strings.ToLower(home) || !isCompressedKeyHex(home) {
				return nil, false
			}
			unique[home] = struct{}{}
		}
	}
	targets := make([]string, 0, len(unique))
	for home := range unique {
		targets = append(targets, home)
	}
	sort.Strings(targets)
	return targets, true
}

func (m *Manager) announcePrivateHomeAcks(target peerSendTarget, pacer *homeControlPacer) error {
	policy := m.messagingPolicySnapshot()
	if m.msgStore == nil || !m.privateHomesEnabledForPolicy(policy) {
		return nil
	}
	own := m.ownIdentity()
	// Before the target's HomeStatus the entry form it applies is unknown;
	// when acknowledgements are owed to it, that status starts one more
	// catch-up (see homeAckPeersByVersion).
	version := m.homeAckVersion(target.identity, false)
	if version == 0 {
		err := m.msgStore.ForEachProtectedAcknowledgementPage(target.identity, 1, own, func(string, []string, messaging.AcknowledgementRoute) error {
			return errAckPageFound
		})
		if !errors.Is(err, errAckPageFound) {
			return err
		}
		if m.homeAckProbeHook != nil {
			m.homeAckProbeHook()
		}
		// The HomeStatus may have arrived while the pages were probed; it then
		// started no catch-up, so this pass sends.
		version = m.homeAckVersion(target.identity, true)
	}
	if version < privateHomeCopyAckVersion {
		return nil
	}
	return m.msgStore.ForEachProtectedAcknowledgementPage(target.identity, maxHomeAckIDs, own, func(recipient string, ids []string, route messaging.AcknowledgementRoute) error {
		if !m.allowNonEnvelopeItemSend(target.identity, sendHomeRecord, route.EgressFloor) {
			return nil
		}
		if pacer != nil && !pacer.wait(len(ids)) {
			return pacer.ctx.Err()
		}
		payload, encodeErr := Encode(MsgHomeAck, HomeAckPayload{
			Recipient: recipient, MessageIDs: ids, Homes: route.Homes, EgressFloor: route.EgressFloor,
		})
		if encodeErr != nil || len(payload) > maxHomeAckPayload {
			return encodeErr
		}
		return m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload, target.ctx)
	})
}
