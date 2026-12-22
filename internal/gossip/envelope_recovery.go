package gossip

import (
	"context"
	"sync"
	"time"
)

// envelopeRecoveryInterval is the least time between two recovery
// reconnects of one peer. Recoveries due in the meantime are coalesced into
// the next reconnect.
const envelopeRecoveryInterval = 10 * time.Minute

const envelopeRecoveryReason = "envelope_filter_recovery"

// envelopeReconnects schedules recovery reconnects. Recovery after a filter
// outage is a reconnect: the new connection runs the ordinary
// connection-time catch-up, exactly as after this node was offline. No
// catch-up answer is matched to a request.
type envelopeReconnects struct {
	mu      sync.Mutex
	pending map[string]*envelopeReconnect // by peer identity
	last    map[string]time.Time          // the peer's last recovery reconnect
	now     func() time.Time              // test seam; nil is time.Now
}

type envelopeReconnect struct {
	since    time.Time           // the latest mark
	outage   bool                // a bound topic's filter is reachable again
	capacity map[string]struct{} // topics refused for local capacity
}

func (r *envelopeReconnects) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// mark schedules a reconnect of identity: for an outage when topic is
// empty, or once topic's filter has a free decision slot.
func (r *envelopeReconnects) mark(identity, topic string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = make(map[string]*envelopeReconnect)
	}
	p := r.pending[identity]
	if p == nil {
		p = &envelopeReconnect{capacity: make(map[string]struct{})}
		r.pending[identity] = p
	}
	p.since = r.clock()
	if topic == "" {
		p.outage = true
	} else {
		p.capacity[topic] = struct{}{}
	}
}

// RecoverEnvelopeTopic is called when a bound topic's filter is reachable
// again after refusing envelopes. Each connected peer eligible for the
// topic is reconnected, at most once per envelopeRecoveryInterval.
func (m *Manager) RecoverEnvelopeTopic(topic string) {
	if !m.envelopeTopicBound(topic) {
		return
	}
	for _, target := range m.admittedPeers("") {
		if m.classTopicAllowed(target.identity, topic) {
			m.envelopeReconnects.mark(target.identity, "")
		}
	}
}

// noteEnvelopeCapacity schedules a reconnect of the peer that sent an
// envelope refused only because the filter's decision slots were full.
func (m *Manager) noteEnvelopeCapacity(identity, topic string) {
	if identity != "" {
		m.envelopeReconnects.mark(identity, topic)
	}
}

// RunEnvelopeReconnects performs the scheduled recovery reconnects.
func (m *Manager) RunEnvelopeReconnects(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.lifecycleCtx.Done():
			return
		case <-ticker.C:
			m.envelopeReconnectTick()
		}
	}
}

// envelopeReconnectTick closes every socket of each peer whose reconnect is
// due, through the ordinary disconnect path. The side that dialled redials;
// both sides request catch-up on the new connection.
func (m *Manager) envelopeReconnectTick() {
	r := &m.envelopeReconnects
	now := r.clock()
	var due []string
	r.mu.Lock()
	for identity, at := range r.last {
		if now.Sub(at) >= envelopeRecoveryInterval {
			delete(r.last, identity)
		}
	}
	for identity, p := range r.pending {
		connectedAt, connected := m.peerConnectedAt(identity)
		for topic := range p.capacity {
			if !m.envelopeTopicBound(topic) {
				delete(p.capacity, topic)
			}
		}
		switch {
		case !connected, connectedAt.After(p.since), !p.outage && len(p.capacity) == 0:
			// No connection, or a newer one already ran its catch-up.
			delete(r.pending, identity)
			continue
		case now.Sub(r.last[identity]) < envelopeRecoveryInterval:
			continue // a zero time is long past
		case !p.outage && !m.envelopeCapacityFree(p.capacity):
			continue
		}
		delete(r.pending, identity)
		if r.last == nil {
			r.last = make(map[string]time.Time)
		}
		r.last[identity] = now
		due = append(due, identity)
	}
	r.mu.Unlock()
	for _, identity := range due {
		for _, peer := range m.identitySockets(identity) {
			m.removeMeshPeerWithReason(peer, envelopeRecoveryReason)
		}
	}
}

func (m *Manager) envelopeCapacityFree(topics map[string]struct{}) bool {
	for topic := range topics {
		if !m.envelopeFilter.EnvelopeCapacityFree(topic) {
			return false
		}
	}
	return true
}

func (m *Manager) peerConnectedAt(identity string) (time.Time, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	peer := m.peers[identity]
	if !admittedPrimaryLocked(identity, peer) {
		return time.Time{}, false
	}
	return peer.ConnectedAt, true
}

// identitySockets returns every open socket of identity, including
// compatibility duplicates, so the reconnect leaves none to be promoted.
func (m *Manager) identitySockets(identity string) []*MeshPeer {
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[*MeshPeer]struct{})
	var sockets []*MeshPeer
	for _, peer := range m.peers {
		if _, dup := seen[peer]; !dup && !peer.closed && peerIdentity(peer) == identity {
			seen[peer] = struct{}{}
			sockets = append(sockets, peer)
		}
	}
	return sockets
}
