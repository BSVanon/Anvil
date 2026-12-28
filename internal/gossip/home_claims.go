package gossip

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	MsgHomeClaim  MessageType = "home_claim"
	MsgHomeRevoke MessageType = "home_revoke"
	MsgHomeAck    MessageType = "home_ack"
	MsgHomeStatus MessageType = "home_status"

	privateHomeProtocolVersion = 1
	privateHomeCopyAckVersion  = 2
	maxHomeRecords             = 200
	maxHomeClaimPayload        = 256 << 10
	maxHomeStatusPayload       = 64 << 10
	maxHomeAckIDs              = 1000
	maxHomeAckPayload          = 2 << 20
)

type HomeClaimPayload struct {
	Records []messaging.PrivateHomeRecord `json:"records"`
}

type HomeRevokePayload struct {
	Member         string               `json:"member"`
	BeforeIssuedAt int64                `json:"beforeIssuedAt"`
	EgressFloor    envelope.EgressFloor `json:"egressFloor,omitempty"`
}

type HomeAckPayload struct {
	Recipient   string               `json:"recipient"`
	MessageIDs  []string             `json:"messageIds"`
	Homes       []string             `json:"homes,omitempty"`
	EgressFloor envelope.EgressFloor `json:"egressFloor,omitempty"`
}

type HomeApplied struct {
	Member      string               `json:"member"`
	IssuedAt    int64                `json:"issuedAt"`
	EgressFloor envelope.EgressFloor `json:"egressFloor,omitempty"`
}

type HomeStatusPayload struct {
	Version int           `json:"version"`
	Applied []HomeApplied `json:"applied,omitempty"`
}

type homeDropLogState struct {
	mu   sync.Mutex
	last time.Time
}

var homeDropLogs sync.Map

func (m *Manager) privateHomesEnabled() bool {
	if m == nil {
		return false
	}
	return m.privateHomesEnabledForPolicy(m.messagingPolicySnapshot())
}

func (m *Manager) privateHomesEnabledForPolicy(policy *MessagingPolicy) bool {
	return policy.PrivateHomes != nil
}

func (m *Manager) ownIdentity() string {
	if m == nil || m.identityKey == nil {
		return ""
	}
	return strings.ToLower(m.identityKey.PubKey().ToDERHex())
}

// BroadcastHomeRecord shares one newly accepted local record with allowed peers.
func (m *Manager) BroadcastHomeRecord(record messaging.PrivateHomeRecord) {
	record.EgressFloor = mergeHomeFloor(record.EgressFloor, m.localHomeFloor())
	m.broadcastHomeRecords([]messaging.PrivateHomeRecord{record}, "")
}

func (m *Manager) announcePrivateHomes(peer *auth.Peer) {
	target, ok := m.targetForPeer(peer)
	if ok {
		m.startHomeCatchUp(target)
	}
}

func (m *Manager) announcePrivateHomesToTarget(target peerSendTarget) {
	_ = m.announcePrivateHomesToTargetContext(m.lifecycleCtx, target)
}

func (m *Manager) announcePrivateHomesToTargetContext(ctx context.Context, target peerSendTarget) bool {
	target.ctx = ctx
	if !m.allowPeerSend(target.identity, sendHomeRecord) {
		return false
	}
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) {
		return false
	}
	if m.sendHomeStatus(target, nil) != nil {
		return false
	}
	pacer := newHomeControlPacer(ctx)
	if !pacer.wait(1) {
		return false
	}
	registry := policy.PrivateHomes
	err := registry.ForEachRecordPage(maxHomeRecords, func(records []messaging.PrivateHomeRecord) error {
		for _, record := range records {
			if record.Signature == "" || !m.homeRecordRoutesToTarget(policy, record, target.identity) {
				continue
			}
			if !m.allowNonEnvelopeItemSend(target.identity, sendHomeRecord, record.EgressFloor) {
				if record.Kind == messaging.PrivateHomeClaim {
					_ = m.sendHomeStatus(target, []HomeApplied{{
						Member: record.Member, IssuedAt: record.IssuedAt, EgressFloor: record.EgressFloor,
					}})
				}
				continue
			}
			if !pacer.wait(1) {
				return ctx.Err()
			}
			payload, encodeErr := Encode(MsgHomeClaim, HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
			if encodeErr != nil || len(payload) > maxHomeClaimPayload {
				return encodeErr
			}
			if err := m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload, ctx); err != nil {
				return err
			}
			if record.Kind == messaging.PrivateHomeClaim {
				if !pacer.wait(2) {
					return ctx.Err()
				}
				if err := m.sendHomeStatus(target, []HomeApplied{{
					Member: record.Member, IssuedAt: record.IssuedAt, EgressFloor: record.EgressFloor,
				}}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		m.logger.Debug("private home sync interrupted", "error_class", netguard.ErrorClass(err))
		return false
	}
	err = registry.ForEachRevocationPage(maxHomeRecords, func(revocations []messaging.PrivateHomeRevocation) error {
		for _, revocation := range revocations {
			if !m.homeMemberRoutesToTarget(policy, revocation.Member, target.identity) ||
				!m.allowNonEnvelopeItemSend(target.identity, sendHomeRecord, revocation.EgressFloor) {
				continue
			}
			if !pacer.wait(1) {
				return ctx.Err()
			}
			payload, encodeErr := Encode(MsgHomeRevoke, HomeRevokePayload{
				Member: revocation.Member, BeforeIssuedAt: revocation.BeforeIssuedAt, EgressFloor: revocation.EgressFloor,
			})
			if encodeErr != nil {
				return encodeErr
			}
			if err := m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload, ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false
	}
	if m.announcePrivateHomeAcks(target, pacer) != nil || m.announcePrivateHomeCopies(target, pacer) != nil {
		return false
	}
	return ctx.Err() == nil
}

func (m *Manager) onHomeStatus(sender string, raw json.RawMessage) error {
	policy := m.messagingPolicySnapshot()
	if !m.privateHomesEnabledForPolicy(policy) || !m.homeControlSenderAllowed(policy, sender) || len(raw) > maxHomeStatusPayload {
		return nil
	}
	var status HomeStatusPayload
	if json.Unmarshal(raw, &status) != nil || status.Version < 1 || len(status.Applied) > maxHomeRecords {
		return nil
	}
	if !m.allowHomeControl(sender, 1+len(status.Applied)) {
		m.logHomeDrop(sender, "private home control rate limited")
		return nil
	}
	ingressFloor := m.originForPeer(sender).Floor
	for i := range status.Applied {
		if status.Applied[i].EgressFloor != 0 && status.Applied[i].EgressFloor != envelope.EgressPublicOK &&
			status.Applied[i].EgressFloor != envelope.EgressMembersOnly {
			return nil
		}
		status.Applied[i].EgressFloor = mergeHomeFloor(status.Applied[i].EgressFloor, ingressFloor)
	}
	sender = strings.ToLower(sender)
	m.mu.Lock()
	peer, ok := m.peers[sender]
	admitted := ok && admittedPrimaryLocked(sender, peer)
	handshake := admitted && peer.privateHomeVersion == 0
	firstStatus := handshake && !peer.privateHomeCatchUpStarted
	statusOwed := handshake && peer.privateHomeStatusOwed // see homeCopyTargets
	if admitted {
		if status.Version > peer.privateHomeVersion {
			peer.privateHomeVersion = status.Version
		}
		peer.privateHomeStatusOwed = false
	}
	members := make([]string, 0, len(status.Applied))
	if admitted {
		for member := range peer.appliedHomeClaims {
			members = append(members, member)
		}
		for _, applied := range status.Applied {
			if isCompressedKeyHex(applied.Member) {
				members = append(members, applied.Member)
			}
		}
	}
	m.mu.Unlock()
	currentClaims, _ := policy.PrivateHomes.CurrentClaims(members)
	if admitted {
		m.mu.Lock()
		if current, currentOK := m.peers[sender]; currentOK && current == peer && admittedPrimaryLocked(sender, current) {
			kept := make(map[string]int64, len(currentClaims))
			keptFloors := make(map[string]envelope.EgressFloor, len(currentClaims))
			for member, issuedAt := range peer.appliedHomeClaims {
				if claim, live := currentClaims[member]; live && claim.IssuedAt == issuedAt &&
					(!policy.TargetedHomes || containsHome(claim.Homes, sender)) {
					kept[member] = issuedAt
					keptFloors[member] = mergeHomeFloor(peer.appliedHomeFloors[member], claim.EgressFloor)
				}
			}
			for _, applied := range status.Applied {
				if claim, live := currentClaims[applied.Member]; live && claim.IssuedAt == applied.IssuedAt &&
					(!policy.TargetedHomes || containsHome(claim.Homes, sender)) {
					kept[applied.Member] = applied.IssuedAt
					keptFloors[applied.Member] = mergeHomeFloor(applied.EgressFloor, claim.EgressFloor)
				}
			}
			peer.appliedHomeClaims = kept
			peer.appliedHomeFloors = keptFloors
		}
		m.mu.Unlock()
	}
	if firstStatus || statusOwed {
		if target, found := m.targetForIdentity(sender); found {
			m.followUpHomeCatchUp(target)
		}
	}
	return nil
}

func (m *Manager) broadcastHomeRecords(records []messaging.PrivateHomeRecord, source string) {
	if !m.privateHomesEnabled() || len(records) == 0 || len(records) > maxHomeRecords {
		return
	}
	policy := m.messagingPolicySnapshot()
	m.pruneAppliedHomeRecords(records)
	for _, record := range records {
		var targets map[string]struct{}
		homes := record.Homes
		if record.Kind != messaging.PrivateHomeClaim {
			homes, _ = policy.PrivateHomes.RoutingHomes(record.Member)
		}
		if containsHome(homes, m.ownIdentity()) {
			m.markHomeOwed(record.Member, homes, record.EgressFloor)
		}
		if policy.TargetedHomes {
			targets = m.homeRecordTargetIdentities(policy, record, source)
		}
		payload, err := Encode(MsgHomeClaim, HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
		if err == nil && len(payload) <= maxHomeClaimPayload {
			m.sendHomeControlToAllowedPeers(payload, source, targets, record.EgressFloor, func(peer string) {
				m.markHomePeerOwed(record.Member, peer, record.EgressFloor)
			})
		}
	}
}

func (m *Manager) pruneAppliedHomeRecords(records []messaging.PrivateHomeRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, record := range records {
		for _, peer := range m.peers {
			if record.Kind != messaging.PrivateHomeClaim || peer.appliedHomeClaims[record.Member] != record.IssuedAt {
				delete(peer.appliedHomeClaims, record.Member)
				delete(peer.appliedHomeFloors, record.Member)
			}
		}
	}
}

func (m *Manager) dropAppliedHomeClaim(member string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, peer := range m.peers {
		delete(peer.appliedHomeClaims, member)
		delete(peer.appliedHomeFloors, member)
	}
}

func (m *Manager) onPrivateHomeRecordChanged(member string, issuedAt int64) {
	m.mu.Lock()
	for _, peer := range m.peers {
		if issuedAt == 0 || peer.appliedHomeClaims[member] != issuedAt {
			delete(peer.appliedHomeClaims, member)
			delete(peer.appliedHomeFloors, member)
		}
	}
	m.mu.Unlock()
	policy := m.messagingPolicySnapshot()
	var currentHomes []string
	if policy.PrivateHomes != nil {
		if route, err := policy.PrivateHomes.RoutingHomesWithFloor(member); err == nil && containsHome(route.Homes, m.ownIdentity()) {
			m.markHomeOwed(member, route.Homes, route.EgressFloor)
			if issuedAt != 0 {
				currentHomes = route.Homes
			}
		}
	}
	if m.capboxStore != nil {
		_ = m.capboxStore.ReconcileHomeSetupDeletes(member, currentHomes, []string{m.ownIdentity()})
	}
}

func (m *Manager) logHomeDrop(sender, reason string) {
	value, _ := homeDropLogs.LoadOrStore(m, &homeDropLogState{})
	state := value.(*homeDropLogState)
	state.mu.Lock()
	defer state.mu.Unlock()
	now := time.Now()
	if !state.last.IsZero() && now.Sub(state.last) < time.Minute {
		return
	}
	state.last = now
	m.logger.Warn(reason, "peer", truncate(sender))
}
