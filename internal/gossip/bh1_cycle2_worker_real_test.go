package gossip

import (
	"context"
	"encoding/hex"
	"runtime"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1Cycle2PopulatedPacedWorkerReconnectAndCancel(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	selfID := hex.EncodeToString(keys[0].PubKey().Compressed())
	targetID := hex.EncodeToString(keys[1].PubKey().Compressed())
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{
		TTLSeconds: 3600, MaxPairMessages: 5000, MaxInboxMessages: 5000, MaxStoreMessages: 5000,
		MaxPairBytes: 64 << 20, MaxInboxBytes: 64 << 20, MaxStoreBytes: 64 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 4, MaxTTL: 3600, AllowedHomes: []string{selfID, targetID}, OwnIdentity: selfID,
	})
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{targetID},
	})
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry})
	t.Cleanup(func() {
		manager.Stop()
		_ = store.Close()
	})
	homes := []string{selfID, targetID}
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, keys[2], homes, time.Now().UnixMilli())
	if err := registry.Apply(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3000; i++ {
		copy := messaging.HomeMessageCopy{Message: messaging.Message{
			MessageID: "paced-" + time.Unix(0, int64(i)).Format("150405.000000000"),
			Sender:    hex.EncodeToString(keys[3].PubKey().Compressed()), Recipient: record.Member,
			MessageBox: "inbox", Body: "x", Timestamp: int64(i + 1),
		}, AttestedBy: selfID, EgressFloor: envelope.EgressMembersOnly}
		if _, err := store.DeliverHomeMessageCopy(copy); err != nil {
			t.Fatal(err)
		}
	}

	firstPeer, firstRemote := cycle2WorkerPeer(t, keys[0], keys[1])
	secondPeer, secondRemote := cycle2WorkerPeer(t, keys[0], keys[1])
	t.Cleanup(func() {
		_ = firstPeer.Stop()
		_ = firstRemote.Stop()
		_ = secondPeer.Stop()
		_ = secondRemote.Stop()
	})
	manager.mu.Lock()
	manager.peers[targetID] = cycle2WorkerMeshPeer(firstPeer, keys[1])
	manager.mu.Unlock()
	baseline := runtime.NumGoroutine()
	var copyFrames atomic.Int64
	manager.applicationWriteHook = func(_ string, _ sendPath, payload []byte) {
		frame, decodeErr := Decode(payload)
		if decodeErr == nil && frame.Type == MsgHomeCopy {
			copyFrames.Add(1)
		}
	}
	firstTarget := peerSendTarget{peer: firstPeer, identityPK: keys[1].PubKey(), identity: targetID}
	firstDone := manager.startHomeCatchUp(firstTarget)
	waitForCycle2CopyFrames(t, &copyFrames, 2000)

	copyFrames.Store(0)
	manager.mu.Lock()
	manager.peers[targetID] = cycle2WorkerMeshPeer(secondPeer, keys[1])
	manager.mu.Unlock()
	secondTarget := peerSendTarget{peer: secondPeer, identityPK: keys[1].PubKey(), identity: targetID}
	secondDone := manager.startHomeCatchUp(secondTarget)
	select {
	case <-firstDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("replacement connection did not cancel the paced worker promptly")
	}
	manager.homeWorkerMu.Lock()
	workers := len(manager.homeWorkers)
	current := manager.homeWorkers[targetID]
	manager.homeWorkerMu.Unlock()
	if workers != 1 || current == nil || current.peer != secondPeer {
		t.Fatalf("replacement workers=%d current=%+v", workers, current)
	}
	waitForCycle2CopyFrames(t, &copyFrames, 2000)

	started := time.Now()
	manager.Stop()
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("manager cancel waited %v for paced worker", elapsed)
	}
	select {
	case <-secondDone:
	default:
		t.Fatal("replacement worker remained after manager cancellation")
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline+1 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if got := runtime.NumGoroutine(); got > baseline+1 {
		t.Fatalf("goroutines after cancel = %d, start=%d", got, baseline)
	}
}

func cycle2WorkerPeer(t *testing.T, self, remote *ec.PrivateKey) (*auth.Peer, *auth.Peer) {
	t.Helper()
	left, right := newMemoryHomeTransportPair()
	local := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, self), Transport: left})
	other := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, remote), Transport: right})
	other.ListenForGeneralMessages(func(context.Context, *ec.PublicKey, []byte) error { return nil })
	if err := local.Start(); err != nil {
		t.Fatal(err)
	}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	return local, other
}

func cycle2WorkerMeshPeer(peer *auth.Peer, key *ec.PrivateKey) *MeshPeer {
	return &MeshPeer{
		Peer: peer, IdentityPK: key.PubKey(), admitted: true, privateHomeVersion: privateHomeProtocolVersion,
		appliedHomeClaims: make(map[string]int64), appliedHomeFloors: make(map[string]envelope.EgressFloor),
	}
}

func waitForCycle2CopyFrames(t *testing.T, frames *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for frames.Load() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := frames.Load(); got < want {
		t.Fatalf("paced copy frames = %d, want at least %d", got, want)
	}
}
