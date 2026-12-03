package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func proveCapsSession(manager *brc31SessionManager, session *auth.PeerSession) {
	manager.proveSession(session.SessionNonce, brc31IdentityOf(session))
}

func provenSessionsOf(manager *brc31SessionManager, identity *ec.PublicKey) int {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if index := manager.identities[identity.ToDERHex()]; index != nil {
		return index.proven.Len()
	}
	return 0
}

// The identity on a first handshake request is unsigned, so a thousand claims
// of identity X, each authenticated at creation, must not push out the
// sessions X really holds.
func TestBRC31UnprovenClaimsNeverEvictProvenSessions(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 5_000, 5_000, 10)
	t.Cleanup(manager.Close)
	x := newBRC31CapsIdentity(t)
	var real []*auth.PeerSession
	for i := range 10 {
		session := addCapsSession(t, manager, fmt.Sprintf("real-%d", i), fmt.Sprintf("real-%d", i), x, false)
		proveCapsSession(manager, session)
		real = append(real, session)
	}
	for i := range 1_000 {
		addCapsSession(t, manager, fmt.Sprintf("claim-%d", i), fmt.Sprintf("claim-%d", i), x, false)
	}
	for _, session := range real {
		if !manager.HasSession(session.SessionNonce) {
			t.Fatalf("proven session %s was evicted by an unproven claim", session.SessionNonce)
		}
	}
	if got := provenSessionsOf(manager, x); got != 10 {
		t.Fatalf("identity holds %d proven sessions, want 10", got)
	}
	if sessions, _ := manager.sizes(); sessions != 1_010 {
		t.Fatalf("manager holds %d sessions, want 1010: claims are bounded by the node and source caps, not the identity cap", sessions)
	}
}

// A new proven session over the identity's cap removes the identity's oldest
// proven session, by creation, and never the new one.
func TestBRC31ProvenSessionOverTheCapEvictsOldestProven(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 1_000, 1_000, 10)
	t.Cleanup(manager.Close)
	x := newBRC31CapsIdentity(t)
	sessions := make([]*auth.PeerSession, 12)
	for i := range sessions {
		sessions[i] = addCapsSession(t, manager, fmt.Sprintf("s-%d", i), fmt.Sprintf("x-%d", i), x, false)
	}
	// Prove the newest ten first, then the two oldest: creation order, not
	// proof order, names the oldest.
	for i := 11; i >= 2; i-- {
		proveCapsSession(manager, sessions[i])
	}
	for _, session := range sessions[2:] {
		if !manager.HasSession(session.SessionNonce) {
			t.Fatalf("session %s was removed before the cap was reached", session.SessionNonce)
		}
	}
	proveCapsSession(manager, sessions[1])
	// sessions[1] became the 11th proven session: the oldest other, [2], goes.
	if manager.HasSession(sessions[2].SessionNonce) {
		t.Fatal("the identity's oldest proven session survived a new proven session over the cap")
	}
	if !manager.HasSession(sessions[1].SessionNonce) {
		t.Fatal("the session that was just proven was removed")
	}
	// sessions[0] is the oldest of all, and is proven now: it must stay, and
	// the oldest other proven session goes.
	proveCapsSession(manager, sessions[0])
	if !manager.HasSession(sessions[0].SessionNonce) {
		t.Fatal("the newly proven session was removed though it is the oldest")
	}
	if manager.HasSession(sessions[1].SessionNonce) {
		t.Fatal("the oldest other proven session survived")
	}
	if got := provenSessionsOf(manager, x); got != 10 {
		t.Fatalf("identity holds %d proven sessions, want 10", got)
	}
}

// A signature proves the sender's key, not the claim a session was opened
// with: a message verified as another identity leaves the session unproven.
func TestBRC31SessionIsProvenOnlyForItsOwnIdentity(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 1_000, 1_000, 10)
	t.Cleanup(manager.Close)
	x, y := newBRC31CapsIdentity(t), newBRC31CapsIdentity(t)
	session := addCapsSession(t, manager, "src", "claims-x", x, false)
	manager.proveSession(session.SessionNonce, y.ToDERHex())
	manager.proveSession("no-such-session", x.ToDERHex())
	manager.proveSession(session.SessionNonce, "")
	if provenSessionsOf(manager, x) != 0 || provenSessionsOf(manager, y) != 0 {
		t.Fatal("a session was proven by a message verified as a different identity")
	}
	manager.proveSession(session.SessionNonce, x.ToDERHex())
	if provenSessionsOf(manager, x) != 1 {
		t.Fatal("a message verified as the session's identity did not prove it")
	}
}

// An honest source whose sessions are all proven loses none of them while
// attacker sources fill the node with unproven sessions.
func TestBRC31HonestProvenSourceLosesNothingToUnprovenSessions(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 40, 20, 10)
	t.Cleanup(manager.Close)
	var honest []*auth.PeerSession
	for i := range 8 {
		session := addCapsSession(t, manager, "honest", fmt.Sprintf("honest-%d", i), newBRC31CapsIdentity(t), false)
		proveCapsSession(manager, session)
		honest = append(honest, session)
	}
	for i := range 400 {
		addCapsSession(t, manager, fmt.Sprintf("attacker-%d", i%4), fmt.Sprintf("attack-%d", i), newBRC31CapsIdentity(t), i%2 == 0)
	}
	for _, session := range honest {
		if !manager.HasSession(session.SessionNonce) {
			t.Fatalf("honest proven session %s was evicted by unproven sessions", session.SessionNonce)
		}
	}
	if sessions, _ := manager.sizes(); sessions != 40 {
		t.Fatalf("manager holds %d sessions, want 40", sessions)
	}
}

// With no unproven session anywhere, the node's cap takes the least recently
// used session of the largest source.
func TestBRC31NodeCapWithOnlyProvenSessionsTakesLeastRecentlyUsedOfLargestSource(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 6, 6, 6)
	t.Cleanup(manager.Close)
	add := func(source, nonce string) *auth.PeerSession {
		session := addCapsSession(t, manager, source, nonce, newBRC31CapsIdentity(t), false)
		proveCapsSession(manager, session)
		return session
	}
	small := add("small", "small-0")
	big := []*auth.PeerSession{add("big", "big-0"), add("big", "big-1"), add("big", "big-2"), add("big", "big-3"), add("big", "big-4")}
	big[0].TouchLastUpdate()
	manager.UpdateSession(big[0])
	add("third", "third-0")
	if manager.HasSession(big[1].SessionNonce) {
		t.Fatal("the largest source's least recently used session survived")
	}
	for _, session := range append([]*auth.PeerSession{small, big[0]}, big[2:]...) {
		if !manager.HasSession(session.SessionNonce) {
			t.Fatalf("session %s was removed out of order", session.SessionNonce)
		}
	}
}

// When the SDK changes a proven session's identity, the new identity is held
// to its cap by removing its oldest other proven session, never the session
// that moved.
func TestBRC31IdentityMoveNeverLeavesAnIdentityOverItsCap(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 1_000, 1_000, 10)
	t.Cleanup(manager.Close)
	x, y := newBRC31CapsIdentity(t), newBRC31CapsIdentity(t)
	// The moving session is the oldest of all, so a removal by age alone
	// would pick it.
	moving := addCapsSession(t, manager, "src-moving", "moving", y, false)
	proveCapsSession(manager, moving)
	var holders []*auth.PeerSession
	for i := range 10 {
		session := addCapsSession(t, manager, fmt.Sprintf("src-%d", i), fmt.Sprintf("x-%d", i), x, false)
		proveCapsSession(manager, session)
		holders = append(holders, session)
	}
	moved := *moving
	moved.PeerIdentityKey = x
	manager.UpdateSession(&moved)
	if !manager.HasSession("moving") {
		t.Fatal("the session that moved identity was removed")
	}
	if manager.HasSession(holders[0].SessionNonce) {
		t.Fatal("the new identity's oldest other proven session survived")
	}
	if got := provenSessionsOf(manager, x); got != 10 {
		t.Fatalf("identity holds %d proven sessions after a move, want 10", got)
	}
	if got := provenSessionsOf(manager, y); got != 0 {
		t.Fatalf("the old identity still holds %d proven sessions", got)
	}
}
