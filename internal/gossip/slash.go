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

	// Dedup: use seen map to prevent gossip loops. Hash the warning payload.
	warnHash := fmt.Sprintf("slash:%s:%s:%s:%d", w.Target, w.Reporter, w.Reason, w.Timestamp)
	m.seenMu.Lock()
	if _, seen := m.seen[warnHash]; seen {
		m.seenMu.Unlock()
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

	// Track locally too
	shouldDeregister := m.slashTracker.addWarning(w)

	payload, err := Encode(MsgSlashWarning, w)
	if err != nil {
		return
	}

	for _, peer := range m.admittedPeers("") {
		_ = peer.peer.ToPeer(context.Background(), payload, peer.identityPK, 5000)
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

// SlashWarningsDropped returns warnings rejected because their reporter did
// not match the authenticated sender.
func (m *Manager) SlashWarningsDropped() int64 {
	return m.slashWarningsDropped.Load()
}
