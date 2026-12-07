package gossip

import (
	"encoding/json"
	"strings"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

const (
	HomeCopyQueueSetup = "queue_setup"
	HomeCopyFeedSetup  = "feed_setup"
	HomeCopyQueueData  = "queue_data"
	HomeCopyFeedData   = "feed_data"
)

type homeSetupWire struct {
	Setup       capbox.HomeSetupCopy `json:"setup"`
	EgressFloor envelope.EgressFloor `json:"egressFloor"`
}

type homeFeedWire struct {
	Feed        capbox.HomeFeedCopy  `json:"feed"`
	EgressFloor envelope.EgressFloor `json:"egressFloor"`
}

// SetCapboxStore adds queues and feeds to the existing named-home copy path.
func (m *Manager) SetCapboxStore(store *capbox.Store) {
	m.capboxStore = store
	if store != nil {
		store.SetHomeFloorResolver(func(owner string) envelope.EgressFloor {
			floor := m.localHomeFloor()
			policy := m.messagingPolicySnapshot()
			if policy.PrivateHomes != nil {
				if claim, ok, err := policy.PrivateHomes.Current(owner); err == nil && ok {
					floor = mergeHomeFloor(floor, claim.EgressFloor)
				}
			}
			return floor
		})
		store.SetHomeHook(m.onCapboxHomeEvent)
	}
}

func (m *Manager) onCapboxHomeEvent(event capbox.HomeEvent) {
	policy := m.messagingPolicySnapshot()
	if m.capboxStore == nil {
		return
	}
	if !m.privateHomesEnabledForPolicy(policy) {
		// Backup homes are off: a delete marker has no co-home to wait for.
		if event.Setup != nil && event.Setup.Deleted {
			_ = m.capboxStore.SetHomeSetupDeleteHomes(event.Setup.Owner, event.Setup.ID, nil, nil)
		}
		return
	}
	claim, ok, err := policy.PrivateHomes.Current(event.Owner)
	if err != nil || !ok || !containsHome(claim.Homes, m.ownIdentity()) {
		if event.Setup != nil && event.Setup.Deleted {
			_ = m.capboxStore.SetHomeSetupDeleteHomes(event.Setup.Owner, event.Setup.ID, nil,
				[]string{m.ownIdentity()})
		}
		return
	}
	floor := mergeHomeFloor(claim.EgressFloor, m.localHomeFloor())
	var item HomeCopyItem
	switch {
	case event.Setup != nil:
		setup := *event.Setup
		if setup.Deleted {
			_ = m.capboxStore.SetHomeSetupDeleteHomes(setup.Owner, setup.ID, claim.Homes, []string{m.ownIdentity()})
		}
		floor = mergeHomeFloor(floor, setup.EgressFloor)
		setup.EgressFloor = floor
		family := HomeCopyQueueSetup
		if setup.Kind == capbox.KindFeed {
			family = HomeCopyFeedSetup
		}
		raw, marshalErr := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: floor})
		if marshalErr != nil {
			return
		}
		item = HomeCopyItem{Family: family, Data: raw}
	case event.Feed != nil:
		feed := *event.Feed
		floor = mergeHomeFloor(floor, feed.EgressFloor)
		feed.EgressFloor = floor
		raw, marshalErr := json.Marshal(homeFeedWire{Feed: feed, EgressFloor: floor})
		if marshalErr != nil {
			return
		}
		item = HomeCopyItem{Family: HomeCopyFeedData, Data: raw}
	case event.QueueMessageID != "" && m.msgStore != nil:
		copy, found, lookupErr := m.msgStore.HomeMessageCopyByID(event.Owner, event.QueueMessageID)
		if lookupErr != nil || !found {
			return
		}
		copy.EgressFloor = mergeHomeFloor(copy.EgressFloor, floor)
		raw, marshalErr := json.Marshal(copy)
		if marshalErr != nil {
			return
		}
		item = HomeCopyItem{Family: HomeCopyQueueData, Data: raw}
	default:
		return
	}
	m.broadcastCapboxHomeItem(event.Owner, claim.Homes, floor, item)
}

func (m *Manager) broadcastCapboxHomeItem(owner string, homes []string, floor envelope.EgressFloor, item HomeCopyItem) {
	if !prepareHomeCopyItem(&item) {
		return
	}
	payload, err := Encode(MsgHomeCopy, HomeCopyPayload{Items: []HomeCopyItem{item}})
	if err != nil || len(payload) > maxHomeCopyPayload {
		return
	}
	m.markHomeOwed(owner, homes, floor)
	targets := m.namedHomeTargets(homes, "")
	// Targets first: a status landing before the debt is recorded is then
	// seen by the tracking, so the item is both sent and owed (F7).
	send := m.homeCopyTargets("", targets, false)
	m.trackHomeCopyTargets(targets, owner, floor, item)
	m.sendHomeCopyItem(payload, send, owner, floor, item)
}

func (m *Manager) announceCapboxHomeCopies(target peerSendTarget, pacer *homeControlPacer, claim messaging.PrivateHomeRecord) error {
	if m.capboxStore == nil {
		return nil
	}
	send := func(floor envelope.EgressFloor, item HomeCopyItem) error {
		if !m.allowNonEnvelopeItemSend(target.identity, sendMessage, floor) {
			return nil
		}
		if !prepareHomeCopyItem(&item) {
			return nil
		}
		if pacer != nil && !pacer.wait(1) {
			return pacer.ctx.Err()
		}
		payload, err := Encode(MsgHomeCopy, HomeCopyPayload{Items: []HomeCopyItem{item}})
		if err != nil || len(payload) > maxHomeCopyPayload {
			return err // an oversized frame can never be sent, so it is never owed
		}
		m.trackHomeCopy(target.identity, claim.Member, floor, item)
		if err := m.sendApplication(target.identity, sendMessage, target.peer, target.identityPK, payload,
			target.ctx); err != nil {
			return err
		}
		m.homeCopyWritten(target.identity, claim.Member, item)
		return nil
	}
	if err := m.capboxStore.ForEachHomeSetup(claim.Member, func(copy capbox.HomeSetupCopy) error {
		if copy.Deleted {
			_ = m.capboxStore.SetHomeSetupDeleteHomes(copy.Owner, copy.ID, claim.Homes, []string{m.ownIdentity()})
		}
		floor := mergeHomeFloor(copy.EgressFloor, claim.EgressFloor)
		copy.EgressFloor = floor
		family := HomeCopyQueueSetup
		if copy.Kind == capbox.KindFeed {
			family = HomeCopyFeedSetup
		}
		raw, err := json.Marshal(homeSetupWire{Setup: copy, EgressFloor: floor})
		if err != nil {
			return err
		}
		return send(floor, HomeCopyItem{Family: family, Data: raw})
	}); err != nil {
		return err
	}
	return m.capboxStore.ForEachHomeFeedCopy(claim.Member, func(copy capbox.HomeFeedCopy) error {
		floor := mergeHomeFloor(copy.EgressFloor, claim.EgressFloor)
		copy.EgressFloor = floor
		raw, err := json.Marshal(homeFeedWire{Feed: copy, EgressFloor: floor})
		if err != nil {
			return err
		}
		return send(floor, HomeCopyItem{Family: HomeCopyFeedData, Data: raw})
	})
}

func (m *Manager) applyCapboxHomeCopy(policy *MessagingPolicy, sender string, item HomeCopyItem) bool {
	if m.capboxStore == nil {
		return false
	}
	ingress := m.originForPeer(sender).Floor
	switch item.Family {
	case HomeCopyQueueSetup, HomeCopyFeedSetup:
		var wire homeSetupWire
		if json.Unmarshal(item.Data, &wire) != nil || !m.homeCopyAllowed(policy, sender, wire.Setup.Owner) {
			return false
		}
		if item.Family == HomeCopyQueueSetup && wire.Setup.Kind != capbox.KindQueue ||
			item.Family == HomeCopyFeedSetup && wire.Setup.Kind != capbox.KindFeed {
			return false
		}
		if !validHomeFloor(wire.EgressFloor) {
			return false
		}
		wire.EgressFloor = mergeHomeFloor(mergeHomeFloor(wire.EgressFloor, wire.Setup.EgressFloor), ingress)
		wire.Setup.EgressFloor = wire.EgressFloor
		result, err := m.capboxStore.ApplyHomeSetupResult(wire.Setup)
		if err == nil && wire.Setup.Deleted {
			if claim, ok, claimErr := policy.PrivateHomes.Current(wire.Setup.Owner); claimErr == nil && ok {
				_ = m.capboxStore.SetHomeSetupDeleteHomes(wire.Setup.Owner, wire.Setup.ID, claim.Homes,
					[]string{m.ownIdentity(), strings.ToLower(sender)})
			}
		}
		if err == nil && result.Outcome == capbox.HomeCopyStored {
			wire.EgressFloor = m.forwardHomeFloor(policy, wire.Setup.Owner, wire.EgressFloor, result.Floor)
			wire.Setup.EgressFloor = wire.EgressFloor
			m.markCopiedOwnerOwed(policy, wire.Setup.Owner, wire.EgressFloor)
			forwarded := item
			if raw, marshalErr := json.Marshal(wire); marshalErr == nil {
				forwarded.Data = raw
				m.forwardAppliedHomeCopy(policy, sender, wire.Setup.Owner, wire.EgressFloor, forwarded)
			}
		}
		// A copy the horizon refused is not applied here: the sender keeps it
		// owed and the owner's other homes still hold it.
		return err == nil && result.Outcome != capbox.HomeCopyRefused
	case HomeCopyFeedData:
		var wire homeFeedWire
		if json.Unmarshal(item.Data, &wire) != nil || !m.homeCopyAllowed(policy, sender, wire.Feed.Owner) {
			return false
		}
		if !validHomeFloor(wire.EgressFloor) {
			return false
		}
		wire.EgressFloor = mergeHomeFloor(mergeHomeFloor(wire.EgressFloor, wire.Feed.EgressFloor), ingress)
		wire.Feed.EgressFloor = wire.EgressFloor
		// A copy that retention drops on arrival is acknowledged as applied
		// (err == nil) but never forwarded or counted as a first application.
		result, err := m.capboxStore.ApplyHomeFeedCopyResult(wire.Feed)
		if err == nil && result.Outcome == capbox.HomeCopyStored {
			wire.EgressFloor = m.forwardHomeFloor(policy, wire.Feed.Owner, wire.EgressFloor, result.Floor)
			wire.Feed.EgressFloor = wire.EgressFloor
			m.markCopiedOwnerOwed(policy, wire.Feed.Owner, wire.EgressFloor)
			forwarded := item
			if raw, marshalErr := json.Marshal(wire); marshalErr == nil {
				forwarded.Data = raw
				m.forwardAppliedHomeCopy(policy, sender, wire.Feed.Owner, wire.EgressFloor, forwarded)
			}
		}
		return err == nil
	}
	return false
}

// forwardHomeFloor is the floor a copy stored here is forwarded at: its floor
// on the wire merged with the stored floor and with the current record's
// floor, the rule direct sends and catch-up apply (B1). The merged floor is
// also what the forwarded data carries, as a direct send does.
func (m *Manager) forwardHomeFloor(policy *MessagingPolicy, owner string, wire, stored envelope.EgressFloor) envelope.EgressFloor {
	floor := mergeHomeFloor(wire, stored)
	if claim, ok, err := policy.PrivateHomes.Current(owner); err == nil && ok {
		floor = mergeHomeFloor(floor, claim.EgressFloor)
	}
	return floor
}

func (m *Manager) markCopiedOwnerOwed(policy *MessagingPolicy, owner string, floor envelope.EgressFloor) {
	if claim, ok, err := policy.PrivateHomes.Current(owner); err == nil && ok {
		m.markHomeOwed(owner, claim.Homes, floor)
	}
}

func validHomeFloor(floor envelope.EgressFloor) bool {
	return floor == envelope.EgressPublicOK || floor == envelope.EgressMembersOnly
}

func homeMessageFamily(copy messaging.HomeMessageCopy) string {
	if strings.HasPrefix(copy.Sender, capbox.SenderPrefix) {
		return HomeCopyQueueData
	}
	return HomeCopyMessageBox
}
