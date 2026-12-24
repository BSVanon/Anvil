package gossip

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/bond"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// orderedKeys returns two identity keys, the one with the higher identity
// string first.
func orderedKeys(t *testing.T) (higher, lower *ec.PrivateKey) {
	t.Helper()
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	if fmt.Sprintf("%x", a.PubKey().Compressed()) < fmt.Sprintf("%x", b.PubKey().Compressed()) {
		a, b = b, a
	}
	return a, b
}

func identityHex(key *ec.PrivateKey) string { return fmt.Sprintf("%x", key.PubKey().Compressed()) }

// serverOn serves handler on an already-bound listener, so a later server can
// take the same host:port.
func serverOn(ln net.Listener, handler http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	return srv
}

// reciprocalPair is a reciprocal seed pair converged so that the higher manager
// holds the lower one only through the socket the lower one dialed. The lower
// node's listener is on a fixed address; stopLowerListener closes it.
type reciprocalPair struct {
	higher, lower     *Manager
	higherID, lowerID string
	lowerURL          string
	lowerAddr         string
	stopLowerListener func()
}

// startReciprocalPair starts the pair and waits for it to converge.
func startReciprocalPair(t *testing.T, ctx context.Context) *reciprocalPair {
	t.Helper()
	hiKey, loKey := orderedKeys(t)
	higher := managerWithKey(t, hiKey, ManagerConfig{})
	lower := managerWithKey(t, loKey, ManagerConfig{})
	t.Cleanup(higher.Stop)
	t.Cleanup(lower.Stop)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lowerSrv := serverOn(ln, lower.MeshHandler())
	t.Cleanup(lowerSrv.Close)
	higherSrv := httptest.NewServer(higher.MeshHandler())
	t.Cleanup(higherSrv.Close)
	p := &reciprocalPair{
		higher: higher, lower: lower,
		higherID: identityHex(hiKey), lowerID: identityHex(loKey),
		lowerURL: websocketURL(lowerSrv.URL), lowerAddr: ln.Addr().String(),
		stopLowerListener: lowerSrv.Close,
	}
	go higher.ConnectSeedWithReconnect(ctx, p.lowerURL, 40*time.Millisecond)
	go lower.ConnectSeedWithReconnect(ctx, websocketURL(higherSrv.URL), 40*time.Millisecond)
	waitForMesh(t, 8*time.Second, func() bool {
		_, named := dialedEndpointFor(higher, p.lowerID)
		return named && higher.PeerCount() == 1 && lower.PeerCount() == 1 &&
			directionForIdentity(higher, p.lowerID) == "inbound"
	})
	return p
}

// The seed URL changes hands while the old identity keeps its own socket open:
// the old identity stops being named within seedRecheckIntervals intervals and
// the new identity is dialed. (Fails on the base: the seed was never dialed
// again while its identity was connected, so the new identity was never reached
// and the old proof stayed.)
func TestSeedProofIsRecheckedWhenTheSeedURLChangesHands(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := startReciprocalPair(t, ctx)

	p.stopLowerListener()
	newKey, _ := ec.NewPrivateKey()
	newID := identityHex(newKey)
	newMgr := managerWithKey(t, newKey, ManagerConfig{})
	defer newMgr.Stop()
	ln, err := net.Listen("tcp", p.lowerAddr)
	if err != nil {
		t.Fatalf("rebind %s: %v", p.lowerAddr, err)
	}
	srv := serverOn(ln, newMgr.MeshHandler())
	defer srv.Close()

	waitForMesh(t, 8*time.Second, func() bool {
		endpoint, ok := dialedEndpointFor(p.higher, newID)
		_, oldNamed := dialedEndpointFor(p.higher, p.lowerID)
		return ok && endpoint == p.lowerURL && !oldNamed
	})
	// The old identity is still connected through its own socket; it is just
	// no longer named by the seed URL.
	if !p.higher.hasIdentityConnection(p.lowerID) {
		t.Fatalf("the case under test needs the old identity still connected")
	}
}

// The seed URL stops answering: the proof is dropped within the same bound.
func TestSeedProofIsDroppedWhenTheSeedStopsAnswering(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := startReciprocalPair(t, ctx)

	p.stopLowerListener()
	waitForMesh(t, 8*time.Second, func() bool {
		_, named := dialedEndpointFor(p.higher, p.lowerID)
		return !named
	})
	if !p.higher.hasIdentityConnection(p.lowerID) {
		t.Fatalf("the case under test needs the identity still connected")
	}
}

// A seed that still answers with the same identity keeps its proof and its
// single connection through many rechecks: the redial ends as a duplicate and
// refreshes the proof without churning the socket.
func TestSeedRecheckKeepsAnUnchangedSeedNamedWithoutChurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := startReciprocalPair(t, ctx)
	before := peerForIdentity(p.higher, p.lowerID)
	time.Sleep(time.Duration(3*seedRecheckIntervals) * 40 * time.Millisecond)
	if _, named := dialedEndpointFor(p.higher, p.lowerID); !named {
		t.Fatal("an unchanged seed stopped being named after rechecks")
	}
	if got := peerForIdentity(p.higher, p.lowerID); got != before || p.higher.PeerCount() != 1 {
		t.Fatalf("a recheck replaced the socket: same=%v peers=%d", got == before, p.higher.PeerCount())
	}
}

// The proof can come from a duplicate refusal after admission, not from a
// successful dial: the lower identity already holds a socket to the higher one,
// so the higher identity's own seed dial always ends as a duplicate. It still
// proved the seed. (Kills the mutant that counts err == nil only.)
func TestSeedProofCountsADuplicateRefusedAfterAdmission(t *testing.T) {
	hiKey, loKey := orderedKeys(t)
	higher := managerWithKey(t, hiKey, ManagerConfig{})
	lower := managerWithKey(t, loKey, ManagerConfig{})
	defer higher.Stop()
	defer lower.Stop()
	higherSrv := httptest.NewServer(higher.MeshHandler())
	lowerSrv := httptest.NewServer(lower.MeshHandler())
	defer higherSrv.Close()
	defer lowerSrv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := lower.ConnectPeer(ctx, websocketURL(higherSrv.URL)); err != nil {
		t.Fatalf("lower identity dial: %v", err)
	}
	loID := identityHex(loKey)
	waitForMesh(t, 5*time.Second, func() bool {
		return directionForIdentity(higher, loID) == "inbound" && higher.hasIdentityConnection(loID)
	})
	go higher.ConnectSeedWithReconnect(ctx, websocketURL(lowerSrv.URL), 40*time.Millisecond)
	waitForMesh(t, 5*time.Second, func() bool {
		endpoint, ok := dialedEndpointFor(higher, loID)
		return ok && endpoint == websocketURL(lowerSrv.URL)
	})
	if directionForIdentity(higher, loID) != "inbound" || higher.PeerCount() != 1 {
		t.Fatalf("the higher identity's own dial succeeded (direction %q, peers %d); the case under test is a duplicate",
			directionForIdentity(higher, loID), higher.PeerCount())
	}
}

// A refusal before admission (the bond check here; the allowlist check is
// TestRefusedSeedDialProvesNothing) never counts as a proof, although the
// handshake already showed the peer's identity.
func TestSeedDialRefusedByTheBondCheckProvesNothing(t *testing.T) {
	bondAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":[]}`))
	}))
	defer bondAPI.Close()
	remoteKey, _ := ec.NewPrivateKey()
	localKey, _ := ec.NewPrivateKey()
	remote := managerWithKey(t, remoteKey, ManagerConfig{})
	local := managerWithKey(t, localKey, ManagerConfig{BondChecker: bond.NewChecker(1, bondAPI.URL)})
	defer remote.Stop()
	defer local.Stop()
	srv := httptest.NewServer(remote.MeshHandler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { local.ConnectSeedWithReconnect(ctx, websocketURL(srv.URL), 40*time.Millisecond); close(done) }()
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done
	local.seedProof.mu.Lock()
	defer local.seedProof.mu.Unlock()
	if len(local.seedProof.ids) != 0 {
		t.Fatalf("a bond-refused seed dial proved %v", local.seedProof.ids)
	}
}
