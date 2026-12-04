package gossip

import (
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestBH1Cycle3ReplacementWaitsForCatchUpWorkerExit(t *testing.T) {
	setStaleDuplicateWindow(t, 100*time.Millisecond)
	keys := backupHomeKeys(t, 5)
	hub := newBackupHomeMeshNode(t, keys[0], 500)
	source := newBackupHomeMeshNode(t, keys[1], 500)
	targetOld := newBackupHomeMeshNode(t, keys[2], 500)
	targetReplacement := newBackupHomeMeshNode(t, keys[2], 500)
	server := httptest.NewServer(hub.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, source, server)

	record := applyBackupClaim(t, source, keys[3], []string{hub.identity, source.identity, targetOld.identity})
	waitForPrivateHomeClaim(t, hub.registry, record.Member)
	waitForPrivateHomeForwardTarget(t, source.manager, record.Member)
	sender := hex.EncodeToString(keys[4].PubKey().Compressed())
	const messageCount = 60
	for i := 0; i < messageCount; i++ {
		message := &messaging.Message{
			MessageID: fmt.Sprintf("cycle3-paced-%03d", i), Sender: sender, Recipient: record.Member,
			MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
		}
		if sent := source.manager.ForwardMessage(message); sent != 1 {
			t.Fatalf("message %d sent to %d homes, want hub", i, sent)
		}
	}
	waitForCycle3StoredMessages(t, hub.store, record.Member, messageCount)

	baseline := runtime.NumGoroutine()
	firstCopy := make(chan struct{})
	releaseFirst := make(chan struct{})
	var blocked atomic.Bool
	var active, maximum atomic.Int32
	hub.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		frame, err := Decode(payload)
		if err != nil || frame.Type != MsgHomeCopy || identity != targetOld.identity {
			return
		}
		current := active.Add(1)
		for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
		}
		if blocked.CompareAndSwap(false, true) {
			close(firstCopy)
			<-releaseFirst
		}
		active.Add(-1)
	}
	released := false
	defer func() {
		if !released {
			close(releaseFirst)
		}
	}()

	connectBackupNode(t, targetOld, server)
	select {
	case <-firstCopy:
	case <-time.After(5 * time.Second):
		t.Fatal("populated catch-up did not reach its first copy")
	}
	hub.manager.homeWorkerMu.Lock()
	firstWorker := hub.manager.homeWorkers[targetOld.identity]
	hub.manager.homeWorkerMu.Unlock()
	if firstWorker == nil {
		t.Fatal("normal connection did not own a catch-up worker")
	}
	waitForMesh(t, time.Second, func() bool {
		return frameIsStale(peerForIdentity(hub.manager, targetOld.identity))
	})

	connectBackupNode(t, targetReplacement, server)
	time.Sleep(500 * time.Millisecond)
	close(releaseFirst)
	released = true
	select {
	case <-firstWorker.done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("replaced catch-up worker did not cancel promptly")
	}
	if got := maximum.Load(); got != 1 {
		t.Fatalf("simultaneous catch-up sends = %d, want one", got)
	}
	waitForCycle3StoredMessages(t, targetReplacement.store, record.Member, 1)

	targetOld.manager.Stop()
	targetReplacement.manager.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline+2 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if got := runtime.NumGoroutine(); got > baseline+2 {
		t.Fatalf("goroutines after replacement shutdown = %d, baseline=%d", got, baseline)
	}
}

func waitForCycle3StoredMessages(t *testing.T, store *messaging.Store, recipient string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		messages, err := store.List(recipient, "inbox")
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	messages, err := store.List(recipient, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("stored messages = %d, want at least %d", len(messages), want)
}
