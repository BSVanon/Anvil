package gossip

import (
	"encoding/json"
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
	claim, ok, err := policy.PrivateHomes.Current(recipient)
	if err != nil || !ok || !containsHome(claim.Homes, m.ownIdentity()) {
		return
	}
	payload, err := Encode(MsgHomeAck, HomeAckPayload{Recipient: recipient, MessageIDs: ids})
	if err != nil || len(payload) > maxHomeAckPayload {
		return
	}
	homes := make(map[string]struct{}, len(claim.Homes))
	for _, home := range claim.Homes {
		if home != m.ownIdentity() {
			homes[home] = struct{}{}
		}
	}
	m.sendToAllowedPeers(payload, "", homes)
}

func (m *Manager) onHomeAck(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || !m.allowlist.isMember(sender) || len(raw) > maxHomeAckPayload {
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
	if ack.Recipient != strings.ToLower(ack.Recipient) || !isCompressedKeyHex(ack.Recipient) {
		return nil
	}
	for _, id := range ack.MessageIDs {
		if !messaging.ValidAckEntry(id) {
			return nil
		}
	}
	claim, ok, err := policy.PrivateHomes.Current(ack.Recipient)
	if err != nil || !ok || !containsHome(claim.Homes, sender) || !containsHome(claim.Homes, m.ownIdentity()) {
		return nil
	}
	if m.msgStore != nil {
		_, _ = m.msgStore.ApplyAcknowledgementEntries(ack.Recipient, ack.MessageIDs, m.ownIdentity())
	}
	return nil
}

func (m *Manager) announcePrivateHomeAcks(target peerSendTarget, pacer *homeControlPacer) {
	if !m.allowNonEnvelopePeerSend(target.identity, sendHomeRecord, envelope.EgressPublicOK) {
		return
	}
	policy := m.messagingPolicySnapshot()
	if m.msgStore == nil || !m.privateHomesEnabledForPolicy(policy) {
		return
	}
	own := m.ownIdentity()
	_ = policy.PrivateHomes.ForEachRecordPage(maxHomeRecords, func(records []messaging.PrivateHomeRecord) error {
		for _, claim := range records {
			if claim.Kind != messaging.PrivateHomeClaim || !containsHome(claim.Homes, own) || !containsHome(claim.Homes, target.identity) {
				continue
			}
			err := m.msgStore.ForEachAcknowledgementPage(claim.Member, maxHomeAckIDs, own, func(ids []string) error {
				if pacer != nil {
					pacer.wait(len(ids))
				}
				payload, encodeErr := Encode(MsgHomeAck, HomeAckPayload{Recipient: claim.Member, MessageIDs: ids})
				if encodeErr != nil || len(payload) > maxHomeAckPayload {
					return encodeErr
				}
				return m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload)
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}
