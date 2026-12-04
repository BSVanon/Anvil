package gossip

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// BroadcastHomeRevoke shares a certificate revocation cutoff.
func (m *Manager) BroadcastHomeRevoke(member string, beforeIssuedAt int64) {
	floor := m.localHomeFloor()
	if policy := m.messagingPolicySnapshot(); policy.PrivateHomes != nil {
		if route, err := policy.PrivateHomes.RoutingHomesWithFloor(member); err == nil {
			floor = mergeHomeFloor(floor, route.EgressFloor)
		}
	}
	m.broadcastHomeRevoke(HomeRevokePayload{Member: member, BeforeIssuedAt: beforeIssuedAt, EgressFloor: floor}, "")
}

func (m *Manager) broadcastHomeRevoke(revoke HomeRevokePayload, source string) {
	if !m.privateHomesEnabled() {
		return
	}
	policy := m.messagingPolicySnapshot()
	if route, err := policy.PrivateHomes.RoutingHomesWithFloor(revoke.Member); err == nil && containsHome(route.Homes, m.ownIdentity()) {
		m.markHomeOwed(revoke.Member, route.Homes, revoke.EgressFloor)
	}
	var targets map[string]struct{}
	if policy.TargetedHomes {
		targets = m.homeMemberTargetIdentities(policy, revoke.Member, source)
	}
	m.dropAppliedHomeClaim(revoke.Member)
	payload, err := Encode(MsgHomeRevoke, revoke)
	if err == nil {
		m.sendHomeControlToAllowedPeers(payload, source, targets, revoke.EgressFloor, func(peer string) {
			m.markHomePeerOwed(revoke.Member, peer, revoke.EgressFloor)
		})
	}
}

func (m *Manager) onHomeRevoke(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || !m.homeControlSenderAllowed(policy, sender) || len(raw) > 1024 || !m.allowHomeControl(sender, 1) {
		return nil
	}
	var revoke HomeRevokePayload
	if json.Unmarshal(raw, &revoke) != nil {
		return nil
	}
	if revoke.EgressFloor != 0 && revoke.EgressFloor != envelope.EgressPublicOK && revoke.EgressFloor != envelope.EgressMembersOnly {
		return nil
	}
	revoke.EgressFloor = mergeHomeFloor(revoke.EgressFloor, m.originForPeer(sender).Floor)
	if policy.TargetedHomes && !m.homeMemberRoutesBetween(policy, revoke.Member, sender, m.ownIdentity()) {
		return nil
	}
	changed, err := policy.PrivateHomes.ApplyRevocationWithFloor(revoke.Member, revoke.BeforeIssuedAt, revoke.EgressFloor)
	if err != nil {
		m.logHomeDrop(sender, "private home revocation refused")
		return nil
	}
	if changed {
		m.broadcastHomeRevoke(revoke, sender)
	}
	return nil
}
