package gossip

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func (m *Manager) forwardAppliedHomeCopy(policy *MessagingPolicy, sender, owner string,
	floor envelope.EgressFloor, item HomeCopyItem,
) {
	claim, ok, err := policy.PrivateHomes.Current(owner)
	if err != nil || !ok || !containsHome(claim.Homes, m.ownIdentity()) ||
		!containsHome(claim.Homes, strings.ToLower(sender)) {
		return
	}
	homes := make([]string, 0, len(claim.Homes))
	for _, home := range claim.Homes {
		if !strings.EqualFold(home, sender) {
			homes = append(homes, home)
		}
	}
	m.markHomeOwed(owner, homes, floor)
	if !prepareHomeCopyItem(&item) {
		return
	}
	payload, err := Encode(MsgHomeCopy, HomeCopyPayload{Items: []HomeCopyItem{item}})
	if err != nil || len(payload) > maxHomeCopyPayload {
		return
	}
	targets := m.namedHomeTargets(claim.Homes, sender)
	capable := m.homeCopyTargets(sender, targets, true)
	for _, target := range capable {
		m.trackHomeCopy(target.identity, owner, floor, item)
	}
	m.sendHomeCopyItem(payload, capable, owner, floor, item)
}
