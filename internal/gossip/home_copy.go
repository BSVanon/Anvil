package gossip

import (
	"encoding/json"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

const (
	HomeCopyMessageBox = "message_box"
	maxHomeCopyItems   = 200
	maxHomeCopyPayload = 2 << 20
)

// HomeCopyItem is the generic named-home copy envelope. Data is decoded by
// Family; BH1 defines message_box and BH2 can add stores without another mesh
// message or routing path.
type HomeCopyItem struct {
	Family string          `json:"family"`
	Data   json.RawMessage `json:"data"`
}

type HomeCopyPayload struct {
	Items []HomeCopyItem `json:"items"`
}

func (m *Manager) announcePrivateHomeCopies(target peerSendTarget, pacer *homeControlPacer) error {
	policy := m.messagingPolicySnapshot()
	if m.msgStore == nil || !m.privateHomesEnabledForPolicy(policy) {
		return nil
	}
	own := m.ownIdentity()
	return policy.PrivateHomes.ForEachRecordPage(maxHomeRecords, func(records []messaging.PrivateHomeRecord) error {
		for _, claim := range records {
			if claim.Kind != messaging.PrivateHomeClaim || !containsHome(claim.Homes, own) || !containsHome(claim.Homes, target.identity) {
				continue
			}
			err := m.msgStore.ForEachHomeMessagePage(claim.Member, 1, func(copies []messaging.HomeMessageCopy) error {
				items := make([]HomeCopyItem, 0, len(copies))
				for _, copy := range copies {
					if !m.allowNonEnvelopeItemSend(target.identity, sendMessage, copy.EgressFloor) {
						continue
					}
					raw, err := json.Marshal(copy)
					if err != nil {
						return err
					}
					items = append(items, HomeCopyItem{Family: HomeCopyMessageBox, Data: raw})
				}
				if len(items) == 0 {
					return nil
				}
				if pacer != nil && !pacer.wait(len(items)) {
					return pacer.ctx.Err()
				}
				payload, err := Encode(MsgHomeCopy, HomeCopyPayload{Items: items})
				if err != nil || len(payload) > maxHomeCopyPayload {
					return err
				}
				return m.sendApplication(target.identity, sendMessage, target.peer, target.identityPK, payload, target.ctx)
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *Manager) onHomeCopy(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if m.msgStore == nil || !m.privateHomesEnabledForPolicy(policy) ||
		!m.homeControlSenderAllowed(policy, sender) || len(raw) > maxHomeCopyPayload {
		return nil
	}
	if !m.allowHomeCopyBytes(sender, len(raw)) {
		m.logHomeDrop(sender, "backup home copy byte rate limited")
		return nil
	}
	var payload HomeCopyPayload
	if json.Unmarshal(raw, &payload) != nil || len(payload.Items) == 0 || len(payload.Items) > maxHomeCopyItems {
		return nil
	}
	if !m.allowHomeControl(sender, len(payload.Items)) {
		m.logHomeDrop(sender, "backup home copy rate limited")
		return nil
	}
	for _, item := range payload.Items {
		if item.Family != HomeCopyMessageBox {
			continue
		}
		var copy messaging.HomeMessageCopy
		if json.Unmarshal(item.Data, &copy) != nil || !m.homeCopyAllowed(policy, sender, copy.Recipient) {
			continue
		}
		if copy.AttestedBy == "local" {
			copy.AttestedBy = strings.ToLower(sender)
		} else if copy.AttestedBy != "sender" && !isCompressedKeyHex(copy.AttestedBy) {
			continue
		}
		if copy.EgressFloor != envelope.EgressPublicOK && copy.EgressFloor != envelope.EgressMembersOnly {
			continue
		}
		if m.originForPeer(sender).Floor == envelope.EgressMembersOnly {
			copy.EgressFloor = envelope.EgressMembersOnly
		}
		if _, err := m.msgStore.DeliverHomeMessageCopy(copy); err != nil {
			m.logMessageQuotaDrop(err)
		} else if claim, ok, claimErr := policy.PrivateHomes.Current(copy.Recipient); claimErr == nil && ok {
			m.markHomeOwed(copy.Recipient, claim.Homes, copy.EgressFloor)
		}
	}
	return nil
}

func (m *Manager) homeCopyAllowed(policy *MessagingPolicy, sender, recipient string) bool {
	claim, ok, err := policy.PrivateHomes.Current(recipient)
	return err == nil && ok && containsHome(claim.Homes, strings.ToLower(sender)) &&
		containsHome(claim.Homes, m.ownIdentity())
}
