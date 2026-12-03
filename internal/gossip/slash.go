package gossip

// Slash warning tracking and enforcement.
// 48-hour grace period. Deregistration (soft slash) after threshold.
// Redistribution of bond value to remaining peers is v2 (requires on-chain).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// --- Manager methods for slash handling ---

// onSlashWarning handles an incoming slash warning from a peer.
func (m *Manager) onSlashWarning(senderPK string, raw json.RawMessage) error {
	var w SlashWarningPayload
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil
	}

	// A warning is direct evidence only: relays and forged reporter fields do
	// not authenticate as the reporter named in the payload.
	if w.Reporter != senderPK {
		m.slashWarningsDropped.Add(1)
		return nil
	}
	if !isCompressedKeyHex(w.Target) || !isCompressedKeyHex(w.Reporter) {
		return nil
	}
	w.Target = strings.ToLower(w.Target)
	if w.Target == senderPK {
		return nil
	}

	// Ignore double_publish warnings entirely. This reason was removed in v1.0.0
	// because second-granular timestamps make it a false-positive factory for fast
	// publishers. Old nodes may still send these — drop silently, don't forward.
	if w.Reason == SlashDoublePublish {
		return nil
	}

	m.presenceMu.RLock()
	if m.knownUnlistedIdentity(w.Reporter) || m.knownUnlistedIdentity(w.Target) {
		m.presenceMu.RUnlock()
		m.slashWarningsDropped.Add(1)
		return nil
	}

	// Dedup: use seen map to prevent gossip loops. Hash the warning payload.
	warnHash := fmt.Sprintf("slash:%s:%s:%s:%d", w.Target, w.Reporter, w.Reason, w.Timestamp)
	m.seenMu.Lock()
	if _, seen := m.seen[warnHash]; seen {
		m.seenMu.Unlock()
		m.presenceMu.RUnlock()
		m.IncrDuplicateArrival()
		return nil
	}
	m.seen[warnHash] = struct{}{}
	m.evictSeenLocked()
	m.seenMu.Unlock()

	m.logger.Warn("slash warning received",
		"target", truncate(w.Target),
		"reason", w.Reason,
		"reporter", truncate(w.Reporter),
		"evidence", w.Evidence)

	shouldDeregister := m.slashTracker.addWarning(w)
	m.presenceMu.RUnlock()

	if shouldDeregister {
		m.logger.Warn("SLASH: peer deregistered after threshold exceeded",
			"target", truncate(w.Target),
			"reason", w.Reason,
			"warnings", len(m.slashTracker.activeWarnings(w.Target)))

		// Disconnect the peer if connected
		m.removePeer(w.Target)

		// Deregister from overlay
		if m.overlayDir != nil {
			m.overlayDir.RemoveSHIPPeerByIdentity(w.Target)
		}
	}

	return nil
}

// broadcastSlashWarning sends a slash warning from this node to all peers.
func (m *Manager) broadcastSlashWarning(target string, reason SlashReason, evidence string) {
	selfPK := m.selfIdentity()
	if !isCompressedKeyHex(target) || !isCompressedKeyHex(selfPK) {
		return
	}

	w := SlashWarningPayload{
		Target:    target,
		Reason:    reason,
		Evidence:  evidence,
		Timestamp: time.Now().Unix(),
		Reporter:  selfPK,
	}

	// Select recipients while presence state is stable, then release the lock
	// before network I/O. A selection made while listed may complete later;
	// the transition deliberately does not hold a lock across sends.
	m.presenceMu.RLock()
	protected := m.knownUnlistedIdentity(w.Reporter) || m.knownUnlistedIdentity(w.Target)
	shouldDeregister := false
	if protected || m.Unlisted() {
		shouldDeregister = m.slashTracker.addWarningHidden(w)
	} else {
		shouldDeregister = m.slashTracker.addWarning(w)
	}
	var recipients []admittedSendPeer
	if !protected {
		if m.Unlisted() {
			recipients = m.memberSendPeers("")
		} else {
			recipients = m.admittedPeers("")
		}
	}
	m.presenceMu.RUnlock()
	warningFloor := envelope.EgressMembersOnly
	view := m.PublicPeerView()
	if view.AllowsIdentity(w.Target) && view.AllowsIdentity(w.Reporter) {
		warningFloor = envelope.EgressPublicOK
	}

	payload, err := Encode(MsgSlashWarning, w)
	if err != nil {
		return
	}

	for _, peer := range recipients {
		if !m.allowNonEnvelopePeerSend(peer.identity, sendSlash, warningFloor) {
			continue
		}
		_ = m.sendApplication(peer.identity, sendSlash, peer.peer, peer.identityPK, payload)
	}

	if shouldDeregister {
		m.logger.Warn("SLASH: peer deregistered (self-detected)",
			"target", truncate(target), "reason", reason)
		go func() {
			m.removePeer(target)
			if m.overlayDir != nil {
				m.overlayDir.RemoveSHIPPeerByIdentity(target)
			}
		}()
	}
}

// selfIdentity returns this node's identity pubkey hex, or empty if no wallet.
func (m *Manager) selfIdentity() string {
	if m.wallet == nil {
		return ""
	}
	ctx := context.Background()
	result, err := m.wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{
		IdentityKey: true,
	}, "anvil")
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", result.PublicKey.Compressed())
}

// SlashWarnings returns active warnings for /stats exposure.
func (m *Manager) SlashWarnings() map[string][]SlashWarningPayload {
	return m.slashTracker.allActive()
}

// PublicSlashWarnings returns the warnings safe for public status routes.
func (m *Manager) PublicSlashWarnings() map[string][]SlashWarningPayload {
	if m == nil {
		return map[string][]SlashWarningPayload{}
	}
	view := m.PublicPeerView()
	if !view.PublishTopology {
		return map[string][]SlashWarningPayload{}
	}
	all := m.slashTracker.allActivePublic()
	visible := make(map[string][]SlashWarningPayload)
	for target, warnings := range all {
		if !view.AllowsIdentity(target) {
			continue
		}
		for _, warning := range warnings {
			if view.AllowsIdentity(warning.Reporter) {
				visible[target] = append(visible[target], warning)
			}
		}
	}
	return visible
}

// SlashWarningsDropped returns warnings rejected because their reporter did
// not match the authenticated sender.
func (m *Manager) SlashWarningsDropped() int64 {
	return m.slashWarningsDropped.Load()
}
