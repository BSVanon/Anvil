package gossip

import (
	"encoding/json"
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
	payload, err := Encode(MsgHomeAck, HomeAckPayload{
		Recipient: recipient, MessageIDs: ids, Homes: route.Homes, EgressFloor: route.EgressFloor,
	})
	if err != nil || len(payload) > maxHomeAckPayload {
		return
	}
	homes := make(map[string]struct{}, len(route.Homes))
	for _, home := range route.Homes {
		if home != m.ownIdentity() {
			homes[home] = struct{}{}
		}
	}
	m.sendHomeControlToAllowedPeers(payload, "", homes, route.EgressFloor, func(peer string) {
		m.markHomePeerOwed(recipient, peer, route.EgressFloor)
	})
}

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
