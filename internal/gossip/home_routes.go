package gossip

import (
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func (m *Manager) homeControlSenderAllowed(policy *MessagingPolicy, sender string) bool {
	if policy == nil || !policy.TargetedHomes {
		return m.allowlist != nil && m.allowlist.isMember(sender)
	}
	return true
}

func (m *Manager) incomingHomeRecordAllowed(policy *MessagingPolicy, sender string, record messaging.PrivateHomeRecord) bool {
	if !policy.TargetedHomes {
		return true
	}
	homes := record.Homes
	if record.Kind != messaging.PrivateHomeClaim {
		homes, _ = policy.PrivateHomes.RoutingHomes(record.Member)
	}
	return containsHome(homes, strings.ToLower(sender)) && containsHome(homes, m.ownIdentity())
}

func (m *Manager) homeRecordRoutesToTarget(policy *MessagingPolicy, record messaging.PrivateHomeRecord, target string) bool {
	if !policy.TargetedHomes {
		return true
	}
	homes := record.Homes
	if record.Kind != messaging.PrivateHomeClaim {
		homes, _ = policy.PrivateHomes.RoutingHomes(record.Member)
	}
	return containsHome(homes, m.ownIdentity()) && containsHome(homes, strings.ToLower(target))
}

func (m *Manager) homeMemberRoutesToTarget(policy *MessagingPolicy, member, target string) bool {
	if !policy.TargetedHomes {
		return true
	}
	return m.homeMemberRoutesBetween(policy, member, m.ownIdentity(), target)
}

func (m *Manager) homeMemberRoutesBetween(policy *MessagingPolicy, member, first, second string) bool {
	homes, _ := policy.PrivateHomes.RoutingHomes(member)
	return containsHome(homes, strings.ToLower(first)) && containsHome(homes, strings.ToLower(second))
}

func (m *Manager) homeRecordTargetIdentities(policy *MessagingPolicy, record messaging.PrivateHomeRecord, source string) map[string]struct{} {
	homes := record.Homes
	if record.Kind != messaging.PrivateHomeClaim {
		homes, _ = policy.PrivateHomes.RoutingHomes(record.Member)
	}
	return m.namedHomeTargets(homes, source)
}

func (m *Manager) homeMemberTargetIdentities(policy *MessagingPolicy, member, source string) map[string]struct{} {
	homes, _ := policy.PrivateHomes.RoutingHomes(member)
	return m.namedHomeTargets(homes, source)
}

func (m *Manager) namedHomeTargets(homes []string, source string) map[string]struct{} {
	targets := make(map[string]struct{}, len(homes))
	for _, home := range homes {
		if home != m.ownIdentity() && !strings.EqualFold(home, source) {
			targets[home] = struct{}{}
		}
	}
	return targets
}

// RestrictedBackupHomes reports named public-class destinations that a closed
// node will deliberately withhold home records and copies from.
func (m *Manager) RestrictedBackupHomes(homes []string) []string {
	if m == nil || m.allowlist == nil || !m.allowlist.enabled() {
		return nil
	}
	var restricted []string
	for _, home := range homes {
		if destination, _ := m.destinationForPeer(home); destination == destinationPublicClass {
			restricted = append(restricted, home)
		}
	}
	sort.Strings(restricted)
	return restricted
}
