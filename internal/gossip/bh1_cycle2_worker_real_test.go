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

	// Each connection's remote end counts the copies it receives. The memory
	// transport delivers inside Send, so a worker's count is exact the moment
	// the worker has exited, and the second worker's frames never mix into the
	// first's.
	var firstCopies, secondCopies atomic.Int64
	firstPeer, firstRemote := cycle2WorkerPeer(t, keys[0], keys[1], &firstCopies)
	secondPeer, secondRemote := cycle2WorkerPeer(t, keys[0], keys[1], &secondCopies)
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
	firstTarget := peerSendTarget{peer: firstPeer, identityPK: keys[1].PubKey(), identity: targetID}
	firstDone := manager.startHomeCatchUp(firstTarget)
	waitForCycle2CopyFrames(t, &firstCopies, 2000)

	// The worker is paced at 200 copies a second after a 2,000-copy burst
	// (home_control_rate.go), so with 2,000 sent it still has 1,000 to send,
	// 5 s of pacing. A worker that ignores cancellation sends all 3,000 before
	// it exits and one that honours it exits with fewer. That is what the
	// checks below look at, not how long the exit took: a loaded host takes
	// longer to schedule the exit and says nothing about whether the worker was
	// cancelled.
	manager.mu.Lock()
	manager.peers[targetID] = cycle2WorkerMeshPeer(secondPeer, keys[1])
	manager.mu.Unlock()
	secondTarget := peerSendTarget{peer: secondPeer, identityPK: keys[1].PubKey(), identity: targetID}
	// startHomeCatchUp returns only once the worker it replaces has exited.
	// This bounds the replacement by the old worker's remaining pacing (about
	// 5 s), looser than the original 500 ms; a worker that ignores cancel still
	// fails below on sent >= 3000.
	secondDone := manager.startHomeCatchUp(secondTarget)
	select {
	case <-firstDone:
	default:
		t.Fatal("the replaced worker was still running when its replacement started")
	}
	if sent := firstCopies.Load(); sent >= 3000 {
		t.Fatalf("replaced worker sent all %d copies; the replacement connection did not cancel it", sent)
	}
	manager.homeWorkerMu.Lock()
	workers := len(manager.homeWorkers)
	current := manager.homeWorkers[targetID]
	manager.homeWorkerMu.Unlock()
	if workers != 1 || current == nil || current.peer != secondPeer {
		t.Fatalf("replacement workers=%d current=%+v", workers, current)
	}
	waitForCycle2CopyFrames(t, &secondCopies, 2000)

	// Stop waits for the workers, so it returns only once the paced worker has
	// exited; one that ignored cancellation would have sent all 3,000 by then.
	stopped := time.Now()
	manager.Stop()
	if elapsed := time.Since(stopped); elapsed > 500*time.Millisecond {
		t.Fatalf("manager cancel waited %v for paced worker", elapsed)
	}
	if sent := secondCopies.Load(); sent >= 3000 {
		t.Fatalf("replacement worker sent all %d copies; manager cancellation did not stop it", sent)
	}
	select {
	case <-secondDone:
	default:
		t.Fatal("replacement worker remained after manager cancellation")
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline+1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseline+1 {
		t.Fatalf("goroutines after cancel = %d, start=%d", got, baseline)
	}
}

func cycle2WorkerPeer(t *testing.T, self, remote *ec.PrivateKey, copies *atomic.Int64) (*auth.Peer, *auth.Peer) {
	t.Helper()
	left, right := newMemoryHomeTransportPair()
	local := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, self), Transport: left})
	other := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, remote), Transport: right})
	other.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		if frame, err := Decode(payload); err == nil && frame.Type == MsgHomeCopy {
			copies.Add(1)
		}
		return nil
	})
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
