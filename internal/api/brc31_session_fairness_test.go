package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc31FairnessIdentity is one identity for manager-level sessions; the
// manager keys sessions by nonce and attributes them by identity and peer
// nonce.
var brc31FairnessIdentity = func() *ec.PublicKey {
	key, err := ec.NewPrivateKey()
	if err != nil {
		panic(err)
	}
	return key.PubKey()
}()

// TestBRC31SessionManagerEvictionWorkIsBounded fills the manager to its cap and
// keeps adding: each add must examine at most one entry per cap it meets to
// choose what to remove, however many sessions are held, and must remove the
// session the documented order names.
func TestBRC31SessionManagerEvictionWorkIsBounded(t *testing.T) {
	const capacity = 1_000
	for _, test := range []struct {
		name    string
		pending bool
		source  func(i int) string // "" leaves the session unattributed
	}{
		{name: "least recently used, one source", source: func(int) string { return "" }},
		{name: "oldest pending, one source", pending: true, source: func(int) string { return "" }},
		{name: "least recently used, many sources", source: func(i int) string { return fmt.Sprintf("source-%d", i) }},
		{name: "oldest pending, many sources", pending: true, source: func(i int) string { return fmt.Sprintf("source-%d", i) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newBRC31SessionManager(time.Hour, capacity, capacity)
			t.Cleanup(manager.Close)
			add := func(i int) *auth.PeerSession {
				// One identity per session keeps the per-identity cap out of
				// this test of the node-wide order.
				key, err := ec.NewPrivateKey()
				if err != nil {
					t.Fatal(err)
				}
				session := &auth.PeerSession{
					SessionNonce: fmt.Sprintf("session-%d", i), PeerNonce: fmt.Sprintf("peer-%d", i),
					PeerIdentityKey: key.PubKey(), IsAuthenticated: !test.pending,
				}
				if source := test.source(i); source != "" {
					manager.bindInitialSource(session.PeerIdentityKey, session.PeerNonce, source)
				}
				if err := manager.AddSession(session); err != nil {
					t.Fatal(err)
				}
				// Pending sessions are unproven and leave oldest first. The
				// others are proven by a verified message, so they leave by
				// least recent use.
				if !test.pending {
					manager.proveSession(session.SessionNonce, brc31IdentityOf(session))
				}
				return session
			}
			first := make([]*auth.PeerSession, capacity)
			for i := range capacity {
				first[i] = add(i)
			}
			// Touch the first ten so the least recently used order differs from
			// insertion order (the SDK touches a session, then updates it).
			if !test.pending {
				for _, session := range first[:10] {
					session.TouchLastUpdate()
					manager.UpdateSession(session)
				}
			}
			before := manager.evictionWork()
			const extra = capacity - 10
			for i := range extra {
				add(capacity + i)
			}
			if visited := manager.evictionWork() - before; visited > extra {
				t.Fatalf("%d adds at the cap examined %d entries to choose what to remove, want at most %d (one per add)", extra, visited, extra)
			}
			if sessions, _ := manager.sizes(); sessions != capacity {
				t.Fatalf("manager holds %d sessions, want %d", sessions, capacity)
			}
			// Pending: the oldest go first. Authenticated: the ten touched are the
			// most recently used and stay.
			survivors, removed := first[extra:], first[:extra]
			if !test.pending {
				survivors, removed = first[:10], first[10:]
			}
			for _, session := range survivors {
				if !manager.HasSession(session.SessionNonce) {
					t.Fatalf("session %s was removed out of order", session.SessionNonce)
				}
			}
			for _, session := range removed {
				if manager.HasSession(session.SessionNonce) {
					t.Fatalf("session %s survived out of order", session.SessionNonce)
				}
			}
		})
	}
}

func addAttributedBRC31Session(t *testing.T, manager *brc31SessionManager, source, nonce string, pending bool) *auth.PeerSession {
	t.Helper()
	_, _, identityWallet := newKeyWallet(t)
	identity, err := identityWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	peerNonce := nonce + "-peer"
	manager.bindInitialSource(identity.PublicKey, peerNonce, source)
	session := &auth.PeerSession{
		SessionNonce: nonce, PeerNonce: peerNonce, PeerIdentityKey: identity.PublicKey, IsAuthenticated: !pending,
	}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestBRC31PerSourceCapRemovesOwnOldestPendingFirst(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 10, 3)
	t.Cleanup(manager.Close)
	const source = "203.0.113.9"
	authenticated := addAttributedBRC31Session(t, manager, source, "source-auth", false)
	oldestPending := addAttributedBRC31Session(t, manager, source, "source-pending-old", true)
	newerPending := addAttributedBRC31Session(t, manager, source, "source-pending-new", true)
	other := addAttributedBRC31Session(t, manager, "203.0.113.10", "other-auth", false)
	addAttributedBRC31Session(t, manager, source, "source-trigger", false)
	if manager.HasSession(oldestPending.SessionNonce) {
		t.Fatal("source cap retained its oldest pending session")
	}
	for _, survivor := range []*auth.PeerSession{authenticated, newerPending, other} {
		if !manager.HasSession(survivor.SessionNonce) {
			t.Fatalf("source cap removed survivor %s", survivor.SessionNonce)
		}
	}
}

func brc31SourceAuthClient(t *testing.T, srv *Server, remote string) (*authhttp.AuthFetch, string) {
	t.Helper()
	_, identity, clientWallet := newKeyWallet(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remote
		srv.Handler().ServeHTTP(w, r)
	})
	return authhttp.New(clientWallet, authhttp.WithHttpClient(newPipeHTTPClient(t, handler))), identity
}

func brc31OpenSession(t *testing.T, client *authhttp.AuthFetch) {
	t.Helper()
	response, err := client.Fetch(context.Background(), "http://node.test/messages/session", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("session request status = %d, want 200", response.StatusCode)
	}
}

// TestBRC31PerSourceCapCannotEvictAnotherSource fills the node's cap with one
// busy source. Its next session removes its own least recently used session,
// not the other source's older authenticated one, whose client keeps working.
func TestBRC31PerSourceCapCannotEvictAnotherSource(t *testing.T) {
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeIdentity,
		BRC31MaxSessions: 3, BRC31MaxPerSource: 2,
	})
	t.Cleanup(srv.Close)

	otherClient, otherIdentity := brc31SourceAuthClient(t, srv, "203.0.113.2:1234")
	brc31OpenSession(t, otherClient)
	busy := make([]string, 3)
	for i := range busy {
		client, identity := brc31SourceAuthClient(t, srv, "203.0.113.1:1234")
		brc31OpenSession(t, client)
		busy[i] = identity
	}
	if srv.brc31Sessions.HasSession(busy[0]) {
		t.Fatal("busy source kept more sessions than its cap")
	}
	for _, identity := range busy[1:] {
		if !srv.brc31Sessions.HasSession(identity) {
			t.Fatalf("busy source lost a session within its cap: %s", identity)
		}
	}
	if !srv.brc31Sessions.HasSession(otherIdentity) {
		t.Fatal("busy source removed another source's authenticated session")
	}
	brc31OpenSession(t, otherClient)
	srv.brc31Sessions.mu.RLock()
	bindings := len(srv.brc31Sessions.bindings)
	srv.brc31Sessions.mu.RUnlock()
	if bindings != 0 {
		t.Fatalf("%d source bindings outlived their handshake requests", bindings)
	}
}

// TestBRC31SessionSourceIsTheRouteGuardClient attributes a session to the
// client routeguard would count its initial request under.
func TestBRC31SessionSourceIsTheRouteGuardClient(t *testing.T) {
	for _, test := range []struct {
		name       string
		trust      bool
		remote     string
		forwarded  string
		want       string
		attributed bool
	}{
		{name: "direct public client", remote: "203.0.113.7:1234", want: "203.0.113.7", attributed: true},
		{name: "untrusted forwarded entry is ignored", remote: "203.0.113.7:1234", forwarded: "198.51.100.9", want: "203.0.113.7", attributed: true},
		{name: "trusted proxy names the client", trust: true, remote: "10.0.0.2:1234", forwarded: "198.51.100.9", want: "198.51.100.9", attributed: true},
		{name: "IPv6 clients share their /64", remote: "[2001:db8:1:2::7]:1234", want: rateLimitKey("2001:db8:1:2::9"), attributed: true},
		{name: "shared address without a forwarded client", remote: "10.0.0.2:1234"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/.well-known/auth", nil)
			request.RemoteAddr = test.remote
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-For", test.forwarded)
			}
			got, attributed := newBRC31WaitAdmission(test.trust, 1).sessionSourceKey(request)
			if attributed != test.attributed || (attributed && got != test.want) {
				t.Fatalf("source = %q, %v; want %q, %v", got, attributed, test.want, test.attributed)
			}
			guardKey, guardAttributed := routeguard.ClientKey(request, test.trust, 1)
			if got != guardKey || attributed != guardAttributed {
				t.Fatalf("source = %q, %v; routeguard client = %q, %v", got, attributed, guardKey, guardAttributed)
			}
		})
	}
}
