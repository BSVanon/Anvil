package gossip

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestPeerListSnapshotDoesNotRetakeMutexBehindWriter(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{})
	manager.peers[identity] = &MeshPeer{IdentityPK: key.PubKey(), admitted: true}
	hidden := manager.unlistedIdentitySnapshot()

	manager.mu.RLock()
	writerStarted := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		close(writerStarted)
		manager.mu.Lock()
		manager.mu.Unlock()
		close(writerDone)
	}()
	<-writerStarted
	runtime.Gosched() // with one P, the writer reaches its blocking Lock first

	readDone := make(chan []PeerInfo, 1)
	go func() { readDone <- manager.peerListLocked(hidden, time.Now()) }()
	select {
	case peers := <-readDone:
		if len(peers) != 1 {
			t.Fatalf("peer snapshot = %+v, want one peer", peers)
		}
	case <-time.After(time.Second):
		manager.mu.RUnlock()
		t.Fatal("peer snapshot retook m.mu while a writer was queued")
	}
	manager.mu.RUnlock()
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("queued writer did not acquire m.mu after the snapshot released it")
	}
}

func TestOperatorPeerListIncludesAndMarksUnlistedPeer(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{})
	manager.peers[identity] = &MeshPeer{IdentityPK: key.PubKey(), admitted: true, unlisted: true}
	if public := manager.PeerList(); len(public) != 0 {
		t.Fatalf("public peer list exposed unlisted peer: %+v", public)
	}
	operator := manager.OperatorPeerList()
	if len(operator) != 1 || operator[0].Identity != identity || !operator[0].Unlisted {
		t.Fatalf("operator peer list = %+v, want marked unlisted peer", operator)
	}
}
