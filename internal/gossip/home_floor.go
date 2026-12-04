package gossip

import "github.com/BSVanon/Anvil/internal/envelope"

func mergeHomeFloor(item, ingress envelope.EgressFloor) envelope.EgressFloor {
	if item == envelope.EgressMembersOnly || ingress == envelope.EgressMembersOnly {
		return envelope.EgressMembersOnly
	}
	if item == envelope.EgressPublicOK || ingress == envelope.EgressPublicOK {
		return envelope.EgressPublicOK
	}
	return envelope.EgressMembersOnly
}

func (m *Manager) localHomeFloor() envelope.EgressFloor {
	if m != nil && m.allowlist != nil && m.allowlist.enabled() {
		return envelope.EgressMembersOnly
	}
	return envelope.EgressPublicOK
}
