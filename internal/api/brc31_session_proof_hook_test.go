package api

import "testing"

// A session is proven by the middleware, after a signed general message
// verifies through it, and not by the handshake alone.
func TestBRC31SessionIsProvenByAVerifiedGeneralMessage(t *testing.T) {
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity, BRC31MaxSessions: 1_000})
	t.Cleanup(srv.Close)
	client, identity := brc31SourceAuthClient(t, srv, "203.0.113.5:1234")
	proven := func() (count int) {
		srv.brc31Sessions.mu.RLock()
		defer srv.brc31Sessions.mu.RUnlock()
		for _, entry := range srv.brc31Sessions.sessions {
			if entry.proven {
				count++
			}
		}
		return count
	}
	brc31OpenSession(t, client)
	if got := proven(); got != 1 {
		t.Fatalf("%d sessions proven after a verified general message, want 1", got)
	}
	srv.brc31Sessions.mu.RLock()
	defer srv.brc31Sessions.mu.RUnlock()
	if index := srv.brc31Sessions.identities[identity]; index == nil || index.proven.Len() != 1 {
		t.Fatalf("identity %s is not indexed with one proven session", identity)
	}
}
