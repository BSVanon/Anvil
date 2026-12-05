package gossip

import (
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestCapboxHomeCopyRequiresCurrentNamedHomes(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	target := newBH2HomeNode(t, 0, keys)
	owner := keys[1]
	sender := hex.EncodeToString(keys[2].PubKey().Compressed())
	outsider := hex.EncodeToString(keys[3].PubKey().Compressed())
	homes := []string{target.identity, sender}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, owner, homes, time.Now(), time.Now().Add(time.Hour))
	if err := target.registry.Apply(t.Context(), record); err != nil {
		t.Fatal(err)
	}

	source, err := capbox.Open(filepath.Join(t.TempDir(), "source-capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	var setup capbox.HomeSetupCopy
	source.SetHomeHook(func(event capbox.HomeEvent) {
		if event.Setup != nil {
			setup = *event.Setup
		}
	})
	if _, _, err := source.Create(record.Member, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: envelope.EgressPublicOK})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyQueueSetup, Data: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := target.manager.onHomeCopy(outsider, payload); err != nil {
		t.Fatal(err)
	}
	if queues, _ := target.boxes.List(record.Member); len(queues) != 0 {
		t.Fatalf("unnamed sender installed %d queues", len(queues))
	}
	if err := target.manager.onHomeCopy(sender, payload); err != nil {
		t.Fatal(err)
	}
	if queues, _ := target.boxes.List(record.Member); len(queues) != 1 || queues[0].ID != setup.ID {
		t.Fatalf("named sender queues = %+v", queues)
	}
}

func TestProtectedStoredQueueCatchUpSendsNoFrameToPublicHome(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBackupHomeMeshNode(t, keys[0], 0)
	target := newBackupHomeMeshNode(t, keys[1], 0)

	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, keys[2], homes, time.Now(), time.Now().Add(time.Hour))
	for _, registry := range []*messaging.PrivateHomeStore{source.registry, target.registry} {
		if err := registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "protected-queue-copy", Sender: "queue:00112233445566778899aabbccddeeff",
		Recipient: record.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: "local", EgressFloor: envelope.EgressMembersOnly}
	if stored, err := source.store.DeliverHomeQueueCopy(copy); err != nil || !stored {
		t.Fatalf("store protected queue copy: stored=%v err=%v", stored, err)
	}
	control := copy
	control.MessageID = "public-queue-control"
	control.Body = "control"
	control.EgressFloor = envelope.EgressPublicOK
	if stored, err := source.store.DeliverHomeQueueCopy(control); err != nil || !stored {
		t.Fatalf("store public queue control: stored=%v err=%v", stored, err)
	}

	var protectedFrames, controlFrames atomic.Int32
	source.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		message, err := Decode(payload)
		if identity != target.identity || err != nil || message.Type != MsgHomeCopy {
			return
		}
		var body HomeCopyPayload
		if json.Unmarshal(message.Data, &body) != nil {
			return
		}
		for _, item := range body.Items {
			var sent messaging.HomeMessageCopy
			if json.Unmarshal(item.Data, &sent) != nil {
				continue
			}
			switch sent.MessageID {
			case copy.MessageID:
				protectedFrames.Add(1)
			case control.MessageID:
				controlFrames.Add(1)
			}
		}
	}
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	peer, ok := source.manager.targetForIdentity(target.identity)
	if !ok {
		t.Fatal("public target is not connected")
	}
	if err := source.manager.announcePrivateHomeCopies(peer, nil); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		_, found, err := target.store.HomeMessageCopyByID(record.Member, control.MessageID)
		return err == nil && found
	})
	if got := protectedFrames.Load(); got != 0 {
		t.Fatalf("protected queue catch-up sent %d home-copy frames to public target", got)
	}
	if got := controlFrames.Load(); got == 0 {
		t.Fatal("public queue control did not exercise the home-copy catch-up path")
	}
	if _, found, err := target.store.HomeMessageCopyByID(record.Member, copy.MessageID); err != nil || found {
		t.Fatalf("public target stored protected queue copy: found=%v err=%v", found, err)
	}
	if _, found, err := target.store.HomeMessageCopyByID(record.Member, control.MessageID); err != nil || !found {
		t.Fatalf("public target missed queue control: found=%v err=%v", found, err)
	}
}

func TestCapboxClosedOwnerCopiesDoNotReachPublicTarget(t *testing.T) {
	manager, target, received := newFloorWriterHarness(t, false)
	store, err := capbox.Open(filepath.Join(t.TempDir(), "closed-capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetFeeds(capbox.FeedOptions{})
	manager.SetCapboxStore(store)
	owner := hex.EncodeToString(backupHomeKeys(t, 1)[0].PubKey().Compressed())
	if _, _, err := store.Create(owner, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	feed, err := store.CreateFeed(owner, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostToFeed(owner, feed.ID, []byte("opaque")); err != nil {
		t.Fatal(err)
	}
	claim := messaging.PrivateHomeRecord{Member: owner, EgressFloor: envelope.EgressMembersOnly}
	if err := manager.announceCapboxHomeCopies(target, nil, claim); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		t.Fatalf("protected capbox copy reached public target: %x", frame)
	default:
	}
}
