package gossip

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/auth"
)

// errPeerRefused is returned by establishAndAuthorizePeer when the peer's
// authenticated identity is not in [mesh] allowed_peers. Callers use
// errors.Is to tell this apart from a handshake failure (timeout, transport
// error), since the two call for different retry/backoff treatment.
var errPeerRefused = errors.New("peer identity not in allowed_peers")

// allowedPeerRefusalLogInterval is the minimum delay between warnings for a
// retained identity.
const allowedPeerRefusalLogInterval = time.Minute

const allowedPeerRefusalLogLimit = 1024

// peerAllowlist restricts a closed mesh to configured member and class peers.
type peerAllowlist struct {
	closed  bool
	set     map[string]struct{} // member identities as lowercase hex
	classes *classPolicy

	mu       sync.Mutex
	lastWarn map[string]time.Time
}

// newPeerAllowlist builds a peerAllowlist from the configured hex identity
// keys. Blank entries are ignored; comparisons are case-insensitive (keys
// are lowercased on both sides, mirroring how identity hex is produced
// elsewhere in this package via fmt.Sprintf("%x", ...)).
func newPeerAllowlist(closed bool, hexKeys []string, classPolicies ...*classPolicy) *peerAllowlist {
	a := &peerAllowlist{closed: closed, lastWarn: make(map[string]time.Time)}
	if len(classPolicies) > 0 {
		a.classes = classPolicies[0]
	}
	for _, k := range hexKeys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if a.set == nil {
			a.set = make(map[string]struct{}, len(hexKeys))
		}
		a.set[k] = struct{}{}
	}
	return a
}

// enabled reports whether the allowlist restricts connections at all.
func (a *peerAllowlist) enabled() bool {
	return a != nil && config.EffectiveMeshClosed(a.closed, len(a.set))
}

// MeshClosure reports the live mesh admission mode and its explicit flag.
func (m *Manager) MeshClosure() (closed, explicit bool) {
	return m.allowlist.enabled(), m.allowlist != nil && m.allowlist.closed
}

// ConfiguredMeshClosed reports the effective mode for a configured allowlist.
func ConfiguredMeshClosed(closed bool, allowedPeers []string) bool {
	return newPeerAllowlist(closed, allowedPeers).enabled()
}

// allows reports whether pkHex may connect. Open meshes allow any identity.
func (a *peerAllowlist) allows(pkHex string) bool {
	if !a.enabled() {
		return true
	}
	if a.isMember(pkHex) {
		return true
	}
	_, classPeer := a.classes.classFor(pkHex)
	return classPeer
}

// isMember reports explicit allowed_peers membership, excluding class peers.
func (a *peerAllowlist) isMember(pkHex string) bool {
	if a == nil {
		return false
	}
	_, ok := a.set[strings.ToLower(pkHex)]
	return ok
}

// shouldLog reports whether a refusal for pkHex should be logged now,
// rate-limiting repeated refusals within the retained, bounded log history.
func (a *peerAllowlist) shouldLog(pkHex string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	var oldestKey string
	var oldestTime time.Time
	var foundOldest bool
	for identity, last := range a.lastWarn {
		if now.Sub(last) >= allowedPeerRefusalLogInterval {
			delete(a.lastWarn, identity)
		} else if !foundOldest || last.Before(oldestTime) {
			oldestKey, oldestTime = identity, last
			foundOldest = true
		}
	}
	key := strings.ToLower(pkHex)
	if _, seen := a.lastWarn[key]; seen {
		return false
	}
	if len(a.lastWarn) >= allowedPeerRefusalLogLimit {
		delete(a.lastWarn, oldestKey)
	}
	a.lastWarn[key] = now
	return true
}

// checkAllowedPeer enforces [mesh] allowed_peers for a freshly authenticated
// peer identity, right after the BRC-31 handshake completes and before any
// of its messages are processed. A refused peer is removed immediately
// (closing its transport); repeated warnings use the bounded log history.
// Returns true if the peer may proceed.
func (m *Manager) checkAllowedPeer(pkHex, direction, endpoint string) bool {
	if m.allowlist == nil || m.allowlist.allows(pkHex) {
		return true
	}
	if m.allowlist.shouldLog(pkHex, time.Now()) {
		m.logger.Warn("peer identity refused: not in [mesh] allowed_peers",
			"peer", truncate(pkHex),
			"direction", direction,
			"endpoint", logaddr.Value(endpoint))
	}
	m.removePeerWithReason(pkHex, "not_allowed")
	return false
}

// establishAndAuthorizePeer completes the BRC-31 handshake for an outbound
// dial — ConnectPeer / ConnectSeedWithReconnect — and checks the resulting
// identity against [mesh] allowed_peers before the caller sends anything
// derived from local state (topic interests, the SHIP directory, catch-up
// requests) to it.
//
// peer.GetAuthenticatedSession(ctx, nil, maxWaitMs) performs (or reuses) the
// handshake only — unlike peer.ToPeer, which performs the same handshake
// then immediately sends a payload on it with no way for the caller to
// intervene in between. Once this returns, go-sdk's autoPersistLastSession
// (on by default, see auth.PeerOptions) means a subsequent ToPeer(ctx, msg,
// nil, ...) call from the same peer reuses this session instead of
// re-handshaking, so callers can go straight to announcing once this
// succeeds.
//
// mp is the exact connection registered under a unique temporary key. On
// success bindPeerIdentity applies the duplicate rule and re-keys that exact
// connection to the authenticated identity. mp.expectedIdentity is non-empty
// for learned peer records and is checked before any local state is sent.
//
// Returns the peer's identity hex and a nil error when the caller may
// proceed. Identity mismatch, self-connection, duplicate, and allowlist errors
// have already closed or detached this exact transport; the caller owns cleanup
// for a plain handshake error.
func (m *Manager) establishAndAuthorizePeer(ctx context.Context, peer *auth.Peer, mp *MeshPeer, endpoint string, maxWaitMs int) (pkHex string, err error) {
	session, err := peer.GetAuthenticatedSession(ctx, nil, maxWaitMs)
	if err != nil {
		return "", fmt.Errorf("handshake: %w", err)
	}
	if m.establishHook != nil {
		m.establishHook(mp)
	}
	senderPK := session.PeerIdentityKey
	pkHex = fmt.Sprintf("%x", senderPK.Compressed())
	if mp.expectedIdentity != "" && pkHex != mp.expectedIdentity {
		m.logger.Debug("mesh peer identity did not match advertisement",
			"endpoint", logaddr.Value(endpoint), "received", truncate(pkHex))
		m.removeMeshPeerWithReason(mp, "identity_mismatch")
		return pkHex, errIdentityMismatch
	}
	if pkHex == m.localIdentity && pkHex != "" {
		m.removeMeshPeerWithReason(mp, "self_connection")
		return pkHex, errSelfConnection
	}

	mp.admissionMu.Lock()
	defer mp.admissionMu.Unlock()
	if !m.allowPeerExact(mp, pkHex, "outbound") {
		return pkHex, errPeerRefused
	}
	balance := 0
	if m.bondChecker != nil && m.bondChecker.Required() {
		balance, err = m.bondChecker.VerifyBond(senderPK)
		if err != nil {
			m.logger.Warn("peer rejected: insufficient bond", "direction", "outbound", "error_class", netguard.ErrorClass(err))
			m.removeMeshPeerWithReason(mp, "bond_rejected")
			return pkHex, fmt.Errorf("%w: %v", errBondRejected, err)
		}
	}
	if _, bindErr := m.bindPeerIdentity(mp, senderPK, true, nil); bindErr != nil {
		return pkHex, bindErr
	}
	if admitErr := m.admitPeer(mp, balance); admitErr != nil {
		return pkHex, admitErr
	}
	return pkHex, nil
}
