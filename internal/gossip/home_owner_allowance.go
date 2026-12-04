package gossip

import (
	"strings"
	"sync"
	"time"
)

const (
	backupHomeNewOwnerDefault = 20
	homeOwnerPeerCacheLimit   = 1024
	homeOwnerWindow           = time.Hour
)

type homeOwnerPeerAllowance struct {
	owners   map[string]time.Time
	lastSeen time.Time
}

type homeOwnerAllowance struct {
	mu    sync.Mutex
	peers map[string]*homeOwnerPeerAllowance
	node  map[string]time.Time
	now   func() time.Time
}

type homeOwnerReservation struct {
	peer, owner       string
	at                time.Time
	insertedPeerOwner bool
	insertedNodeOwner bool
}

func (m *Manager) reserveHomeOwner(peer, owner string, configuredLimit int) (homeOwnerReservation, bool) {
	limit := configuredLimit
	if limit < 1 {
		limit = backupHomeNewOwnerDefault
	}
	peer, owner = strings.ToLower(peer), strings.ToLower(owner)
	state := &m.homeOwnerAllowance
	state.mu.Lock()
	defer state.mu.Unlock()
	now := time.Now()
	if state.now != nil {
		now = state.now()
	}
	state.pruneLocked(now)
	if state.peers == nil {
		state.peers = make(map[string]*homeOwnerPeerAllowance)
		state.node = make(map[string]time.Time)
	}
	peerRate := state.peers[peer]
	if peerRate == nil {
		for len(state.peers) >= homeOwnerPeerCacheLimit {
			state.evictOldestPeerLocked()
		}
		peerRate = &homeOwnerPeerAllowance{owners: make(map[string]time.Time)}
		state.peers[peer] = peerRate
	}
	_, peerKnown := peerRate.owners[owner]
	_, nodeKnown := state.node[owner]
	if !peerKnown && len(peerRate.owners) >= limit || !nodeKnown && len(state.node) >= limit {
		peerRate.lastSeen = now
		return homeOwnerReservation{}, false
	}
	reservation := homeOwnerReservation{peer: peer, owner: owner, at: now}
	if !peerKnown {
		peerRate.owners[owner] = now
		reservation.insertedPeerOwner = true
	}
	if !nodeKnown {
		state.node[owner] = now
		reservation.insertedNodeOwner = true
	}
	peerRate.lastSeen = now
	return reservation, true
}

func (m *Manager) rollbackHomeOwner(reservation homeOwnerReservation) {
	state := &m.homeOwnerAllowance
	state.mu.Lock()
	defer state.mu.Unlock()
	if peerRate := state.peers[reservation.peer]; peerRate != nil && reservation.insertedPeerOwner && peerRate.owners[reservation.owner] == reservation.at {
		delete(peerRate.owners, reservation.owner)
	}
	if reservation.insertedNodeOwner && state.node[reservation.owner] == reservation.at {
		delete(state.node, reservation.owner)
	}
}

func (a *homeOwnerAllowance) pruneLocked(now time.Time) {
	cutoff := now.Add(-homeOwnerWindow)
	for owner, admittedAt := range a.node {
		if !admittedAt.After(cutoff) {
			delete(a.node, owner)
		}
	}
	for peer, rate := range a.peers {
		for owner, admittedAt := range rate.owners {
			if !admittedAt.After(cutoff) {
				delete(rate.owners, owner)
			}
		}
		if len(rate.owners) == 0 && !rate.lastSeen.After(cutoff) {
			delete(a.peers, peer)
		}
	}
}

func (a *homeOwnerAllowance) evictOldestPeerLocked() {
	oldestPeer := ""
	var oldest time.Time
	for peer, rate := range a.peers {
		if oldestPeer == "" || rate.lastSeen.Before(oldest) {
			oldestPeer, oldest = peer, rate.lastSeen
		}
	}
	delete(a.peers, oldestPeer)
}
