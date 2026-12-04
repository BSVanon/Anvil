package gossip

import (
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1PrivateHomeCatchUpFirstStatusDoesNotStartSecondWorker(t *testing.T) {
	manager, peer, identity := bh1CatchUpPeer(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	manager.applicationWriteHook = func(_ string, _ sendPath, payload []byte) {
		frame, err := Decode(payload)
		if err == nil && frame.Type == MsgHomeStatus {
			entered <- struct{}{}
			<-release
		}
	}
	defer close(release)
	go manager.announcePrivateHomes(peer)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first catch-up worker did not start")
	}
	raw, _ := json.Marshal(HomeStatusPayload{Version: privateHomeProtocolVersion})
	if err := manager.onHomeStatus(identity, raw); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
		t.Fatal("first status started a second catch-up worker for one connection")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestBH1PrivateHomeCatchUpShutdownWaitsForWorker(t *testing.T) {
	manager, peer, _ := bh1CatchUpPeer(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	manager.applicationWriteHook = func(_ string, _ sendPath, payload []byte) {
		frame, err := Decode(payload)
		if err == nil && frame.Type == MsgHomeStatus {
			entered <- struct{}{}
			<-release
		}
	}
	go manager.announcePrivateHomes(peer)
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("catch-up worker did not start")
	}
	stopped := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopped)
	}()
	early := false
	select {
	case <-stopped:
		early = true
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("manager did not finish shutdown after catch-up worker exited")
	}
	if early {
		t.Fatal("manager shutdown returned while its catch-up worker was still running")
	}
}

func TestBH1HomeControlLimiterBoundsIdentityChurnAndNodeAggregate(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	for i := 0; i < 1500; i++ {
		manager.allowHomeControl("identity-"+strconv.Itoa(i), 1)
	}
	if got := len(manager.homeRates); got > 1024 {
		t.Fatalf("home-control identity cache grew to %d entries", got)
	}

	aggregate := NewManager(ManagerConfig{})
	if !aggregate.allowHomeControl("first", int(homeControlWorkBurst)) {
		t.Fatal("initial node-wide burst was refused")
	}
	if aggregate.allowHomeControl("rotated", 1) {
		t.Fatal("rotating identity reset the node-wide home-control bucket")
	}
}

func TestBH1HomeControlLimiterExpiresDisconnectedIdentity(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	manager := NewManager(ManagerConfig{})
	manager.homeRateNow = func() time.Time { return now }
	if !manager.allowHomeControl("departed", 1) {
		t.Fatal("initial control item refused")
	}
	manager.markHomeControlDisconnected("departed")
	now = now.Add(homeControlDisconnectGrace + time.Second)
	if !manager.allowHomeControl("current", 1) {
		t.Fatal("control item after disconnect grace refused")
	}
	manager.homeRateMu.Lock()
	_, retained := manager.homeRates["departed"]
	manager.homeRateMu.Unlock()
	if retained {
		t.Fatal("disconnected identity remained in limiter cache after grace")
	}
}

func TestBH1UnnamedSenderCannotRelayHomeRecord(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	homes := []string{node.identity, hex.EncodeToString(keys[1].PubKey().Compressed())}
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, keys[2], homes, time.Now().UnixMilli())
	raw, _ := json.Marshal(HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
	unnamed := hex.EncodeToString(keys[3].PubKey().Compressed())
	if err := node.manager.onHomeClaim(unnamed, raw); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := node.registry.Current(record.Member); err != nil || ok {
		t.Fatalf("record relayed by unnamed sender was stored: present=%v err=%v", ok, err)
	}
}

func TestBH1HomeCopyChargesPaddedEmptyFrameBeforeDecode(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	sender := hex.EncodeToString(keys[1].PubKey().Compressed())
	raw := json.RawMessage(`{"items":[],"padding":"` + strings.Repeat("x", 64<<10) + `"}`)
	if err := node.manager.onHomeCopy(sender, raw); err != nil {
		t.Fatal(err)
	}
	node.manager.homeRateMu.Lock()
	_, charged := node.manager.homeRates[sender]
	node.manager.homeRateMu.Unlock()
	if !charged {
		t.Fatal("padded empty home_copy frame consumed no pre-decode budget")
	}
}

func TestBH1HomeCopyByteCostAndNodeWideBound(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	first := hex.EncodeToString(keys[1].PubKey().Compressed())
	raw := json.RawMessage(`{"items":[],"padding":"` + strings.Repeat("x", 512<<10) + `"}`)
	if err := node.manager.onHomeCopy(first, raw); err != nil {
		t.Fatal(err)
	}
	node.manager.homeRateMu.Lock()
	remaining := node.manager.homeRates[first].byteTokens
	node.manager.homeRateMu.Unlock()
	want := float64(homeControlByteBurst - len(raw))
	if remaining != want {
		t.Fatalf("large frame byte tokens = %.0f, want %.0f", remaining, want)
	}

	aggregate := NewManager(ManagerConfig{})
	if !aggregate.allowHomeCopyBytes("first", homeControlByteBurst) {
		t.Fatal("initial node-wide byte burst was refused")
	}
	if aggregate.allowHomeCopyBytes("rotated", 64<<10) {
		t.Fatal("rotating peer reset the node-wide home-copy byte bucket")
	}
}

func bh1CatchUpPeer(t *testing.T) (*Manager, *auth.Peer, string) {
	t.Helper()
	manager, _, _, keys := privateHomeManager(t)
	identity := hex.EncodeToString(keys["allowed"].PubKey().Compressed())
	transport := &silentHomeTransport{sent: make(chan struct{})}
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, keys["self"]), Transport: transport})
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Stop() })
	manager.mu.Lock()
	manager.peers[identity] = &MeshPeer{
		Peer: peer, IdentityPK: keys["allowed"].PubKey(), admitted: true,
		appliedHomeClaims: make(map[string]int64),
	}
	manager.mu.Unlock()
	return manager, peer, identity
}
