package gossip

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// --- unit level: admitPeer's max_peers enforcement in isolation ---

// injectUnadmittedPeer registers a fresh, unauthenticated-but-identified
// MeshPeer directly under its identity key, mirroring the state
// bindPeerIdentity leaves a socket in right before admitPeer runs. Tests in
// this file use it to drive admitPeer without a live handshake.
func injectUnadmittedPeer(t *testing.T, m *Manager) *MeshPeer {
	t.Helper()
	key := mustPublicKey(t)
	mp := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key}
	m.peers[fmt.Sprintf("%x", key.Compressed())] = mp
	return mp
}

// TestAdmitPeerEnforcesMaxPeersCap proves the cap itself: non-exempt peers
// beyond max_peers are refused with errMeshFull, closed with reasonMeshFull,
// and counted; peers at or under the cap are admitted normally.
func TestAdmitPeerEnforcesMaxPeersCap(t *testing.T) {
	m := NewManager(ManagerConfig{MaxPeers: 2})
	first := injectUnadmittedPeer(t, m)
	second := injectUnadmittedPeer(t, m)
	third := injectUnadmittedPeer(t, m)

	if err := m.admitPeer(first, 0); err != nil {
		t.Fatalf("first admit: %v", err)
	}
	if err := m.admitPeer(second, 0); err != nil {
		t.Fatalf("second admit: %v", err)
	}
	if err := m.admitPeer(third, 0); !errors.Is(err, errMeshFull) {
		t.Fatalf("third admit error = %v, want errMeshFull", err)
	}

	if !third.closed || third.closeReason != reasonMeshFull {
		t.Fatalf("refused peer closed=%v reason=%q, want closed=true reason=%q", third.closed, third.closeReason, reasonMeshFull)
	}
	if first.closed || second.closed {
		t.Fatal("peers under the cap must not be closed")
	}
	status := m.PeerCapStatus()
	if status != (PeerCapStatus{Max: 2, Count: 2, Refusals: 1}) {
		t.Fatalf("PeerCapStatus() = %+v, want {Max:2 Count:2 Refusals:1}", status)
	}
}

// TestAdmitPeerExemptionsBypassMaxPeersCap proves each of the three exempt
// categories is accepted (and not counted) even once max_peers is already
// reached by ordinary peers.
func TestAdmitPeerExemptionsBypassMaxPeersCap(t *testing.T) {
	t.Run("seed", func(t *testing.T) {
		m := NewManager(ManagerConfig{MaxPeers: 1})
		filler := injectUnadmittedPeer(t, m)
		if err := m.admitPeer(filler, 0); err != nil {
			t.Fatalf("filler admit: %v", err)
		}
		seedKey := mustPublicKey(t)
		seedPeer := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: seedKey, seed: true}
		m.peers[fmt.Sprintf("%x", seedKey.Compressed())] = seedPeer
		if err := m.admitPeer(seedPeer, 0); err != nil {
			t.Fatalf("seed refused despite being exempt: %v", err)
		}
		if got := m.PeerCapStatus().Count; got != 1 {
			t.Fatalf("PeerCapStatus().Count = %d, want 1 (seed must not count)", got)
		}
	})

	t.Run("allow-listed", func(t *testing.T) {
		keyA := mustPublicKey(t)
		keyB := mustPublicKey(t)
		hexA := fmt.Sprintf("%x", keyA.Compressed())
		hexB := fmt.Sprintf("%x", keyB.Compressed())
		m := NewManager(ManagerConfig{MaxPeers: 1, AllowedPeers: []string{hexA, hexB}})
		peerA := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: keyA}
		peerB := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: keyB}
		m.peers[hexA] = peerA
		m.peers[hexB] = peerB
		if err := m.admitPeer(peerA, 0); err != nil {
			t.Fatalf("first allow-listed peer refused: %v", err)
		}
		if err := m.admitPeer(peerB, 0); err != nil {
			t.Fatalf("second allow-listed peer refused despite being over max_peers=1: %v", err)
		}
		if got := m.PeerCapStatus().Count; got != 0 {
			t.Fatalf("PeerCapStatus().Count = %d, want 0 (closed-mode peers must not count)", got)
		}
	})

	t.Run("bonded", func(t *testing.T) {
		m := NewManager(ManagerConfig{MaxPeers: 1, BondChecker: bond.NewChecker(1, "http://unused.invalid")})
		peerA := injectUnadmittedPeer(t, m)
		peerB := injectUnadmittedPeer(t, m)
		if err := m.admitPeer(peerA, 5000); err != nil {
			t.Fatalf("first bonded peer refused: %v", err)
		}
		if err := m.admitPeer(peerB, 7000); err != nil {
			t.Fatalf("second bonded peer refused despite being over max_peers=1: %v", err)
		}
		if got := m.PeerCapStatus().Count; got != 0 {
			t.Fatalf("PeerCapStatus().Count = %d, want 0 (bonded peers must not count)", got)
		}
	})
}

// TestMeshCapExemptsReconnectingSeedByIdentity proves the identity-based
// seed lookup (isSeedIdentity): a configured seed that reconnects inbound
// (MeshPeer.seed is only ever set on the dial-time connection options, so
// an inbound socket can never see it directly) is still exempt once this
// node has learned that identity as a seed via an earlier outbound dial.
func TestMeshCapExemptsReconnectingSeedByIdentity(t *testing.T) {
	m := NewManager(ManagerConfig{MaxPeers: 1})
	seedKey := mustPublicKey(t)
	seedIdentity := fmt.Sprintf("%x", seedKey.Compressed())
	m.noteSeedIdentity(seedIdentity)

	filler := injectUnadmittedPeer(t, m)
	if err := m.admitPeer(filler, 0); err != nil {
		t.Fatalf("filler admit: %v", err)
	}

	seedPeer := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: seedKey, Direction: "inbound"}
	m.peers[seedIdentity] = seedPeer
	if err := m.admitPeer(seedPeer, 0); err != nil {
		t.Fatalf("reconnecting seed refused despite being at cap: %v", err)
	}
	if got := m.PeerCapStatus().Count; got != 1 {
		t.Fatalf("PeerCapStatus().Count = %d, want 1 (seed must not count)", got)
	}
}

// TestExchangeCandidatesRespectsMaxPeersCap proves peer exchange will not
// knowingly dial past max_peers even when its own, smaller
// max_exchange_peers sub-cap has room.
func TestExchangeCandidatesRespectsMaxPeersCap(t *testing.T) {
	m := NewManager(ManagerConfig{PeerExchange: true, MaxExchangePeers: 8, MaxPeers: 1})
	now := time.Now()
	m.pex.candidates["02candidate"] = &peerCandidate{
		Identity: "02candidate", URL: "wss://candidate.example/mesh", AdvertisedAt: now,
	}
	filler := mustPublicKey(t)
	m.peers[fmt.Sprintf("%x", filler.Compressed())] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: filler, admitted: true}

	if got := m.exchangeCandidates(now); len(got) != 0 {
		t.Fatalf("exchangeCandidates selected %d at max_peers cap (max_exchange_peers=8 is not the limiter here)", len(got))
	}
}

// --- integration level: the live admission sites (AcceptPeer, ConnectPeer) ---

// TestMeshCapLiveRefusesBeyondCapAndReusesFreedSlot drives the cap through
// the real BRC-31 handshake end to end: a third ordinary peer is refused
// while the hub holds two, a seed stays exempt even then, and disconnecting
// one ordinary peer frees its slot for the next arrival.
func TestMeshCapLiveRefusesBeyondCapAndReusesFreedSlot(t *testing.T) {
	walletHub, _ := newIdentity(t)
	hub := NewManager(ManagerConfig{Wallet: walletHub, LocalInterests: []string{""}, MaxPeers: 2})
	t.Cleanup(hub.Stop)
	ts := httptest.NewServer(hub.MeshHandler())
	defer ts.Close()
	wsURL := websocketURL(ts.URL)

	walletP1, _ := newIdentity(t)
	walletP2, _ := newIdentity(t)
	walletP3, _ := newIdentity(t)
	p1 := NewManager(ManagerConfig{Wallet: walletP1, LocalInterests: []string{""}})
	p2 := NewManager(ManagerConfig{Wallet: walletP2, LocalInterests: []string{""}})
	p3 := NewManager(ManagerConfig{Wallet: walletP3, LocalInterests: []string{""}})
	t.Cleanup(p1.Stop)
	t.Cleanup(p2.Stop)
	t.Cleanup(p3.Stop)

	if err := p1.ConnectPeer(t.Context(), wsURL); err != nil {
		t.Fatalf("p1 connect: %v", err)
	}
	if err := p2.ConnectPeer(t.Context(), wsURL); err != nil {
		t.Fatalf("p2 connect: %v", err)
	}
	// hub.PeerCount() includes a socket the instant it is accepted, before
	// hub's own read loop has processed that peer's first message and
	// admitted it (admission for an inbound connection runs asynchronously
	// in handlePeerMessage, not synchronously inside the dialer's
	// ConnectPeer call). Waiting on PeerCapStatus().Count instead waits for
	// the cap's own accounting — admitted, non-exempt peers — so p3 below
	// cannot race in while hub has accepted but not yet admitted p1 or p2.
	waitForMesh(t, 5*time.Second, func() bool { return hub.PeerCapStatus().Count == 2 })

	// hub's refusal is local bookkeeping on hub's side (errMeshFull never
	// crosses the wire — see its doc comment), so p3's own ConnectPeer here
	// reflects only p3's own local admission of hub, not hub's decision
	// about p3; it is not a useful signal and is discarded, matching how
	// TestMeshCapRefusalBacksOffInsteadOfTightRedial checks the refusing
	// side's own state rather than the dialer's return value.
	_ = p3.ConnectPeer(t.Context(), wsURL)
	pollPeerCountSettles(t, hub, 2, 3, 3*time.Second)
	if status := hub.PeerCapStatus(); status != (PeerCapStatus{Max: 2, Count: 2, Refusals: 1}) {
		t.Fatalf("hub.PeerCapStatus() = %+v, want {Max:2 Count:2 Refusals:1}", status)
	}

	// A seed dial from the hub's side stays exempt even while the hub holds
	// two ordinary peers at its cap.
	walletSeed, _ := newIdentity(t)
	seedListener := NewManager(ManagerConfig{Wallet: walletSeed, LocalInterests: []string{""}})
	t.Cleanup(seedListener.Stop)
	seedTS := httptest.NewServer(seedListener.MeshHandler())
	defer seedTS.Close()
	if _, _, _, err := hub.connectPeer(t.Context(), websocketURL(seedTS.URL), connectPeerOptions{seed: true}); err != nil {
		t.Fatalf("hub's seed dial refused despite being exempt: %v", err)
	}
	waitForMesh(t, 5*time.Second, func() bool { return hub.PeerCount() == 3 })
	if status := hub.PeerCapStatus(); status != (PeerCapStatus{Max: 2, Count: 2, Refusals: 1}) {
		t.Fatalf("hub.PeerCapStatus() after seed dial = %+v, want {Max:2 Count:2 Refusals:1} (seed must not count)", status)
	}

	// Free p1's slot, then confirm the previously refused p3 gets in.
	p1.Stop()
	waitForMesh(t, 5*time.Second, func() bool { return hub.PeerCount() == 2 })

	// p3's own manager still holds its first, hub-refused connection as a
	// stale entry: a bare ConnectPeer call has no transport.Done() watcher
	// to clean one up on a remote-initiated close (only the seed loop and
	// peer exchange watch that, for their own reconnect bookkeeping — see
	// manager_seed.go and pex_dial.go). Redialing on p3 itself would collide
	// with that stale entry as a same-manager duplicate, which is a bare-
	// ConnectPeer retry limitation, not a mesh_full cap concern. A fresh
	// manager sharing p3's wallet dials as the exact identity hub refused,
	// without that unrelated collision.
	p3Retry := NewManager(ManagerConfig{Wallet: walletP3, LocalInterests: []string{""}})
	t.Cleanup(p3Retry.Stop)
	if err := p3Retry.ConnectPeer(t.Context(), wsURL); err != nil {
		t.Fatalf("p3 retry after a slot freed: %v", err)
	}
	// Same reasoning as p1/p2 above: wait for the cap's own count (p2 +
	// p3, the seed stays exempt) rather than the raw, accept-time peer
	// count, so the assertion below cannot read hub mid-admission.
	waitForMesh(t, 5*time.Second, func() bool { return hub.PeerCapStatus().Count == 2 })
	if status := hub.PeerCapStatus(); status != (PeerCapStatus{Max: 2, Count: 2, Refusals: 1}) {
		t.Fatalf("hub.PeerCapStatus() after reuse = %+v, want {Max:2 Count:2 Refusals:1} (refusal count must not grow on success)", status)
	}
}

// TestMeshCapRefusalBacksOffInsteadOfTightRedial proves the dial side's
// existing peer-exchange back-off (noteExchangeFailure /
// candidate.NextTry — see dialExchangeCandidate) handles a mesh_full
// refusal: one dial attempt, then no retry in later dial rounds.
//
// The test runs the dial rounds itself (exchangeCandidates, what each tick of
// RunPeerExchange runs) instead of letting a 20 ms ticker race the dial:
// between a refused connection closing and the candidate's NextTry being set,
// a tick landing there on a loaded host redialed, which is a window of
// scheduling, not a back-off failure. A round is taken once the first dial has
// finished and recorded its back-off, and each later round must select
// nothing.
func TestMeshCapRefusalBacksOffInsteadOfTightRedial(t *testing.T) {
	allowLoopbackExchangeDial.Store(true)
	t.Cleanup(func() { allowLoopbackExchangeDial.Store(false) })

	keyA, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyFull, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	mgrA := managerWithKey(t, keyA, ManagerConfig{PeerExchange: true, MaxExchangePeers: 2})
	mgrFull := managerWithKey(t, keyFull, ManagerConfig{MaxPeers: 1})
	t.Cleanup(mgrA.Stop)
	t.Cleanup(mgrFull.Stop)

	filler := injectUnadmittedPeer(t, mgrFull)
	if err := mgrFull.admitPeer(filler, 0); err != nil {
		t.Fatalf("filler admit: %v", err)
	}

	var requests atomic.Int32
	handler := mgrFull.MeshHandler()
	serverFull := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer serverFull.Close()

	identityFull := fmt.Sprintf("%x", keyFull.PubKey().Compressed())
	mgrA.observePeerAdvert(&envelope.Envelope{
		Topic: "mesh:heartbeat", Pubkey: identityFull, Timestamp: time.Now().Unix(),
		Payload: `{"mesh_url":"` + websocketURL(serverFull.URL) + `"}`,
	})

	// The refused connection is closed and removed (closeDetachedPeer calls the
	// transport's closeFunc after the peer has left the table) before the dial
	// records its back-off, and a dial round that ran right there would redial.
	// The hook runs a round at that exact point, on the dialing goroutine, so
	// the window is reached on every run rather than by a ticker's luck.
	var windowMu sync.Mutex
	var windowRounds [][]*peerCandidate
	mgrA.establishHook = func(mp *MeshPeer) {
		closeTransport := mp.closeFunc
		mp.closeFunc = func() error {
			round := mgrA.exchangeCandidates(time.Now())
			windowMu.Lock()
			windowRounds = append(windowRounds, round)
			windowMu.Unlock()
			return closeTransport()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := mgrA.exchangeCandidates(time.Now())
	if len(first) != 1 || first[0].Identity != identityFull {
		t.Fatalf("first dial round selected %d candidates, want the full node", len(first))
	}
	dialed := make(chan struct{})
	go func() {
		mgrA.dialExchangeCandidate(ctx, first[0])
		close(dialed)
	}()
	<-dialed
	if got := requests.Load(); got != 1 {
		t.Fatalf("first dial made %d requests, want 1", got)
	}
	if !candidateHasBackoff(mgrA, identityFull) {
		t.Fatal("mesh-full refusal left no back-off on the candidate")
	}
	for round := 0; round < 5; round++ {
		if again := mgrA.exchangeCandidates(time.Now()); len(again) != 0 {
			t.Fatalf("round %d redialed the refused peer without backing off", round)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("mesh-full refusal requests=%d, want 1 (back-off should prevent an immediate retry)", got)
	}
	windowMu.Lock()
	t.Logf("closeFunc ran %d time(s) during the dial", len(windowRounds))
	for i, round := range windowRounds {
		if len(round) != 0 {
			t.Errorf("a dial round at the moment the refused connection closed selected %d candidates (close %d): the candidate was dialable between closing and its back-off", len(round), i)
		}
	}
	windowMu.Unlock()
	// The hub drops the refused connection on its own goroutine; wait for the
	// count to settle rather than read it mid-removal.
	waitForMesh(t, 5*time.Second, func() bool { return mgrFull.PeerCount() == 1 })
}
