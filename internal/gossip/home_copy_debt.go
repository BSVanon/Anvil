package gossip

import (
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func (m *Manager) peerSupportsHomeCopyAck(identity string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	peer := m.peers[strings.ToLower(identity)]
	return peer != nil && admittedPrimaryLocked(strings.ToLower(identity), peer) &&
		peer.privateHomeVersion >= privateHomeCopyAckVersion
}

// owes reports whether the co-home still has an unacknowledged item.
func (d *homeCopyPeerDebt) owes() bool {
	return d != nil && (len(d.items) > 0 || d.overflow)
}

// idle reports whether the peer's entry can be dropped: nothing is owed and
// its one retry timer is neither pending nor running.
func (d *homeCopyPeerDebt) idle() bool {
	return !d.owes() && !d.scheduled
}

// trackHomeCopy records item as owed to the co-home identity. Debt is only
// recorded for a co-home the provenance floor allows the item to reach
// (the same decision the send applies): an item withheld from a public
// destination is never owed to it, so it is never retried toward it.
func (m *Manager) trackHomeCopy(identity, owner string, floor envelope.EgressFloor, item HomeCopyItem) {
	identity = strings.ToLower(identity)
	debt, ok := prepareHomeCopyDebt(owner, &item)
	if !ok || !m.peerSupportsHomeCopyAck(identity) ||
		!m.allowNonEnvelopePeerSend(identity, sendHomeRecord, floor) {
		return
	}
	m.homeCopyAck.mu.Lock()
	if m.homeCopyAck.peers == nil {
		m.homeCopyAck.peers = make(map[string]*homeCopyPeerDebt)
	}
	peer := m.homeCopyAck.peers[identity]
	if peer == nil {
		if len(m.homeCopyAck.peers) >= maxHomeCopyDebtPeers {
			m.homeCopyAck.mu.Unlock()
			m.markHomePeerOwed(owner, identity, floor)
			return
		}
		peer = &homeCopyPeerDebt{items: make(map[string]homeCopyDebt)}
		m.homeCopyAck.peers[identity] = peer
	}
	// seen marks the item as produced at or after the current pass started,
	// so the pass's sweep keeps it (sweepHomeCopyDebt).
	debt.seen = m.homeCopyAck.pass
	if _, exists := peer.items[item.ID]; exists || len(peer.items) < maxHomeCopyDebtItems {
		peer.items[item.ID] = debt
	} else {
		peer.overflow, peer.overflowSeen = true, m.homeCopyAck.pass
	}
	m.homeCopyAck.mu.Unlock()
	m.markHomePeerOwed(owner, identity, floor)
	m.scheduleHomeCopyRetry(identity)
}

func (m *Manager) trackHomeCopyTargets(targets map[string]struct{}, owner string,
	floor envelope.EgressFloor, item HomeCopyItem,
) {
	for identity := range targets {
		m.trackHomeCopy(identity, owner, floor, item)
	}
}

func (m *Manager) homeCopyAckForPeer(identity string) bool {
	m.homeCopyAck.mu.Lock()
	defer m.homeCopyAck.mu.Unlock()
	return m.homeCopyAck.peers[strings.ToLower(identity)].owes()
}

func (m *Manager) homeCopyRetryDelay() time.Duration {
	if m.homeCopyAck.retryBase > 0 {
		return m.homeCopyAck.retryBase
	}
	return time.Minute
}

// scheduleHomeCopyRetry arms the peer's single retry timer while it owes
// something. Re-tracking an item never resets the backoff; only an applied
// acknowledgement that empties the debt does (onHomeCopyAck).
func (m *Manager) scheduleHomeCopyRetry(identity string) {
	identity = strings.ToLower(identity)
	if m.lifecycleCtx.Err() != nil {
		return
	}
	m.homeCopyAck.mu.Lock()
	if m.homeCopyAck.stopping || m.lifecycleCtx.Err() != nil {
		m.homeCopyAck.mu.Unlock()
		return
	}
	peer := m.homeCopyAck.peers[identity]
	if peer == nil || peer.scheduled || !peer.owes() {
		m.homeCopyAck.mu.Unlock()
		return
	}
	if peer.backoff == 0 {
		peer.backoff = m.homeCopyRetryDelay()
	}
	delay := peer.backoff
	peer.scheduled = true
	m.homeCopyAck.wg.Add(1)
	m.homeCopyAck.mu.Unlock()
	go func() {
		defer m.homeCopyAck.wg.Done()
		m.waitHomeCopyRetry(identity, delay)
	}()
}

func (m *Manager) stopHomeCopyRetries() {
	m.homeCopyAck.mu.Lock()
	m.homeCopyAck.stopping = true
	m.homeCopyAck.mu.Unlock()
	m.homeCopyAck.wg.Wait()
}

// waitHomeCopyRetry is the body of a peer's one retry timer. When it fires
// with nothing owed it ends without a catch-up; new debt or a reconnect
// starts the next one.
func (m *Manager) waitHomeCopyRetry(identity string, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-m.lifecycleCtx.Done():
		return
	}
	m.homeCopyAck.mu.Lock()
	peer := m.homeCopyAck.peers[identity]
	if !peer.owes() {
		if peer != nil {
			peer.scheduled = false
			delete(m.homeCopyAck.peers, identity)
		}
		m.homeCopyAck.mu.Unlock()
		return
	}
	m.homeCopyAck.mu.Unlock()
	target, connected := m.targetForIdentity(identity)
	if !connected {
		// A disconnected co-home is not retried: the timer ends and the debt
		// stays. The reconnect catch-up re-tracks what is still owed and arms
		// the next timer, so a long outage holds no goroutine.
		m.homeCopyAck.mu.Lock()
		if peer := m.homeCopyAck.peers[identity]; peer != nil {
			peer.scheduled = false
		}
		m.homeCopyAck.mu.Unlock()
		return
	}
	if done := m.startHomeCatchUp(target); done != nil {
		select {
		case <-done:
		case <-m.lifecycleCtx.Done():
			return
		}
	}
	m.homeCopyAck.mu.Lock()
	if peer := m.homeCopyAck.peers[identity]; peer != nil {
		peer.scheduled = false
		if peer.owes() {
			peer.backoff = min(peer.backoff*2, homeCopyRetryMaximum)
		} else {
			delete(m.homeCopyAck.peers, identity)
		}
	}
	m.homeCopyAck.mu.Unlock()
	if m.lifecycleCtx.Err() == nil {
		m.scheduleHomeCopyRetry(identity)
	}
}

// beginHomeCopyPass raises the copy pass counter as a catch-up pass starts
// and returns the pass's number.
func (m *Manager) beginHomeCopyPass() uint64 {
	m.homeCopyAck.mu.Lock()
	defer m.homeCopyAck.mu.Unlock()
	m.homeCopyAck.pass++
	return m.homeCopyAck.pass
}

// sweepHomeCopyDebt runs after catch-up pass completed for identity. Debt
// that pass did not produce, and that was not sent while it ran, is for an
// item the store no longer holds in that form (superseded, trimmed, deleted
// or expired) or no longer sends to the peer: it can never be acknowledged,
// so it is dropped rather than retried forever. Overflow not raised during
// the pass is cleared the same way.
func (m *Manager) sweepHomeCopyDebt(identity string, pass uint64) {
	identity = strings.ToLower(identity)
	dropped := make(map[string]struct{})
	m.homeCopyAck.mu.Lock()
	if peer := m.homeCopyAck.peers[identity]; peer != nil {
		for id, debt := range peer.items {
			if debt.seen < pass {
				dropped[debt.owner] = struct{}{}
				delete(peer.items, id)
			}
		}
		if peer.overflow && peer.overflowSeen < pass {
			peer.overflow = false
		}
		if peer.idle() {
			delete(m.homeCopyAck.peers, identity)
		}
	}
	m.homeCopyAck.mu.Unlock()
	for owner := range dropped {
		m.clearHomeOwnerOwed(owner, identity)
	}
}
