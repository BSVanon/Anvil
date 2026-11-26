package gossip

import "time"

// Per-peer rate limiting for inbound SHIP sync messages (MsgSHIPSync),
// separate from the general gossip envelope bucket (peerRate, 30/s burst
// 100 — see manager_seed.go's allowPeerMessage) that onData, onMsgForward,
// onACMEChallenge, and onDataRequest already share. SHIP sync was never
// covered by that bucket, and its traffic shape is different enough —
// bursty on connect, then nearly silent — to need its own, much smaller
// budget rather than borrowing room from the envelope bucket.
//
// Sizing: a newly admitted peer receives one full-directory announceSHIP
// from each side (one MsgSHIPSync frame each), and onSHIPSync relays any
// newly learned entries onward (forwardSHIPToAll), so a node mid-convergence
// can see a handful more from the same sender as the mesh catches up.
// TestSHIPFullMeshLoopQuiesces and TestSHIPConflictingClaimsQuiesceInCycle
// (ship_forward_e2e_test.go) are this package's existing worst-case
// convergence exercises; instrumenting them during development showed at
// most 7 SHIP sync messages received from any one sender. shipSyncBurst
// gives that almost 6x headroom for a larger or slower-converging mesh
// before anything is dropped, and ReannounceToAll only runs once per
// configured interval (45 minutes in cmd/anvil) — far below
// shipSyncPerSecond — so legitimate sustained traffic never approaches the
// refill rate either. A peer sending SHIP sync faster than this is not
// doing a directory exchange any more.
const (
	shipSyncPerSecond = 2.0
	shipSyncBurst     = 40.0
)

// shipSyncRate tracks the token bucket and the once-a-minute log throttle
// for one peer's inbound SHIP sync traffic.
type shipSyncRate struct {
	tokens     float64
	lastSeen   time.Time
	lastWarnAt time.Time
}

// allowPeerSHIPSync applies the per-peer SHIP sync budget in onSHIPSync.
// Unlike allowPeerMessage, exceeding it never closes the connection or
// raises a slash warning: a dropped SHIP sync is self-healing (the next
// re-announce or relay repairs the directory) and a flood here reads as a
// bug before it reads as an attack. The drop is still counted
// (IncrSHIPSyncDropped, surfaced on /mesh/status) and logged, but at most
// once a minute per peer so a sustained flood cannot also become a logging
// flood.
func (m *Manager) allowPeerSHIPSync(peerPK string) bool {
	now := time.Now()
	m.shipRateMu.Lock()
	defer m.shipRateMu.Unlock()
	sr, ok := m.shipRates[peerPK]
	if !ok {
		m.shipRates[peerPK] = &shipSyncRate{tokens: shipSyncBurst - 1, lastSeen: now}
		return true
	}
	sr.tokens += now.Sub(sr.lastSeen).Seconds() * shipSyncPerSecond
	if sr.tokens > shipSyncBurst {
		sr.tokens = shipSyncBurst
	}
	sr.lastSeen = now
	if sr.tokens < 1 {
		m.IncrSHIPSyncDropped()
		if now.Sub(sr.lastWarnAt) > time.Minute {
			sr.lastWarnAt = now
			m.logger.Warn("peer SHIP sync rate-limited, dropping", "peer", truncate(peerPK))
		}
		return false
	}
	sr.tokens--
	return true
}

// clearSHIPRateIfDisconnected drops this identity's SHIP sync bucket once no
// connection remains for it, mirroring clearPeerRateIfDisconnected
// (dupconn.go) for the general gossip bucket.
func (m *Manager) clearSHIPRateIfDisconnected(identity string) {
	if identity == "" || m.hasIdentityConnection(identity) {
		return
	}
	m.shipRateMu.Lock()
	delete(m.shipRates, identity)
	m.shipRateMu.Unlock()
}
