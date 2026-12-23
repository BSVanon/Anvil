package api

import (
	"testing"
	"time"
)

// At a source's cap, a client that shares the source cannot push out a session
// a signed message has verified through while an unproven session of the source
// is held: the unproven one goes first, whether the proven one is the least
// recently used (it was opened first) or is waiting on a certificate exchange.
func TestBRC31PerSourceCapKeepsProvenSessionsWhileUnprovenOnesExist(t *testing.T) {
	for _, test := range []struct {
		name          string
		provenPending bool
	}{
		{name: "proven and least recently used"},
		{name: "proven and pending again", provenPending: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newBRC31SessionManager(time.Hour, 10, 3)
			t.Cleanup(manager.Close)
			const source = "203.0.113.9"
			proven := addAttributedBRC31Session(t, manager, source, "proven", test.provenPending)
			manager.proveSession(proven.SessionNonce, brc31IdentityOf(proven))
			oldestUnproven := addAttributedBRC31Session(t, manager, source, "unproven-old", false)
			newerUnproven := addAttributedBRC31Session(t, manager, source, "unproven-new", false)
			addAttributedBRC31Session(t, manager, source, "trigger", false)

			if !manager.HasSession(proven.SessionNonce) {
				t.Fatal("the source cap removed a proven session while unproven sessions of the source were held")
			}
			if manager.HasSession(oldestUnproven.SessionNonce) {
				t.Fatal("the source cap kept its oldest unproven session")
			}
			if !manager.HasSession(newerUnproven.SessionNonce) {
				t.Fatal("the source cap removed a newer unproven session before the oldest")
			}
		})
	}
}

// At a source's cap the oldest unproven pending session goes first, ahead of an
// older unproven session that is not pending, and the walk skips a proven
// session that was returned to pending: the pending list's front is not the
// victim just because it is first. Without the pending walk the oldest unproven
// session would go instead; without its skip of proven entries the proven
// session would.
func TestBRC31PerSourceCapTakesTheUnprovenPendingSessionFirst(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 10, 3)
	t.Cleanup(manager.Close)
	const source = "203.0.113.9"
	proven := addAttributedBRC31Session(t, manager, source, "proven-pending", true)
	manager.proveSession(proven.SessionNonce, brc31IdentityOf(proven))
	olderUnproven := addAttributedBRC31Session(t, manager, source, "unproven-authenticated", false)
	unprovenPending := addAttributedBRC31Session(t, manager, source, "unproven-pending", true)
	addAttributedBRC31Session(t, manager, source, "trigger", false)

	if manager.HasSession(unprovenPending.SessionNonce) {
		t.Fatal("the source cap kept its unproven pending session")
	}
	if !manager.HasSession(olderUnproven.SessionNonce) {
		t.Fatal("the source cap removed an older unproven session before the unproven pending one")
	}
	if !manager.HasSession(proven.SessionNonce) {
		t.Fatal("the source cap removed a proven session while an unproven pending one was held")
	}
}
