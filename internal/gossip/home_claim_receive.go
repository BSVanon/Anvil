package gossip

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

var errHomeOwnerAllowance = errors.New("backup home new-owner allowance exhausted")

// errHomeOwnerLookup replaces a store error so no raw error is kept with a peer's record.
var errHomeOwnerLookup = errors.New("backup home owner lookup failed")

func (m *Manager) onHomeClaim(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || !m.homeControlSenderAllowed(policy, sender) || len(raw) > maxHomeClaimPayload {
		return nil
	}
	var payload HomeClaimPayload
	if json.Unmarshal(raw, &payload) != nil || len(payload.Records) == 0 || len(payload.Records) > maxHomeRecords {
		m.logHomeDrop(sender, "invalid home_claim payload")
		return nil
	}
	if !m.allowHomeControl(sender, len(payload.Records)) {
		m.logHomeDrop(sender, "private home control rate limited")
		return nil
	}
	ingressFloor := m.originForPeer(sender).Floor
	for i := range payload.Records {
		floor := payload.Records[i].EgressFloor
		if floor != 0 && floor != envelope.EgressPublicOK && floor != envelope.EgressMembersOnly {
			m.logHomeDrop(sender, "invalid private home provenance floor")
			return nil
		}
		payload.Records[i].EgressFloor = mergeHomeFloor(floor, ingressFloor)
	}
	if policy.TargetedHomes {
		for _, record := range payload.Records {
			if !m.incomingHomeRecordAllowed(policy, sender, record) {
				m.logHomeDrop(sender, "private home record was not routed to a named home")
				return nil
			}
		}
	}
	results := m.applyAllowedHomeRecords(policy, sender, payload.Records)
	accepted := make([]messaging.PrivateHomeRecord, 0, len(payload.Records))
	applied := make([]HomeApplied, 0, len(payload.Records))
	members := make([]string, 0, len(payload.Records))
	for i, record := range payload.Records {
		if results[i] == nil {
			accepted = append(accepted, record)
		} else {
			m.logHomeDrop(sender, "private home record refused")
		}
		if record.Kind == messaging.PrivateHomeClaim {
			members = append(members, record.Member)
		}
	}
	currentClaims, _ := policy.PrivateHomes.CurrentClaims(members)
	for _, record := range payload.Records {
		if current, ok := currentClaims[record.Member]; ok && current.IssuedAt >= record.IssuedAt {
			applied = append(applied, HomeApplied{
				Member: record.Member, IssuedAt: current.IssuedAt, EgressFloor: current.EgressFloor,
			})
		}
	}
	if len(accepted) > 0 {
		m.broadcastHomeRecords(accepted, sender)
	}
	if target, ok := m.targetForIdentity(sender); ok {
		_ = m.sendHomeStatus(target, applied)
	}
	return nil
}

func (m *Manager) applyAllowedHomeRecords(policy *MessagingPolicy, sender string, records []messaging.PrivateHomeRecord) []error {
	if m.allowlist != nil && m.allowlist.enabled() {
		return policy.PrivateHomes.ApplyBatch(context.Background(), records)
	}
	results := make([]error, len(records))
	admitted := make([]messaging.PrivateHomeRecord, 0, len(records))
	indices := make([]int, 0, len(records))
	reservations := make([]homeOwnerReservation, 0, len(records))
	for i, record := range records {
		known, err := policy.PrivateHomes.KnownOwner(record.Member)
		if err != nil {
			results[i] = errHomeOwnerLookup
			continue
		}
		reservation := homeOwnerReservation{}
		if !known {
			var allowed bool
			reservation, allowed = m.reserveHomeOwner(sender, record.Member, policy.BackupHomeNewOwnersPerHour)
			if !allowed {
				results[i] = errHomeOwnerAllowance
				continue
			}
		}
		admitted = append(admitted, record)
		indices = append(indices, i)
		reservations = append(reservations, reservation)
	}
	batchResults := policy.PrivateHomes.ApplyBatch(context.Background(), admitted)
	for i, result := range batchResults {
		results[indices[i]] = result
		if result != nil && reservations[i].owner != "" {
			m.rollbackHomeOwner(reservations[i])
		}
	}
	return results
}
