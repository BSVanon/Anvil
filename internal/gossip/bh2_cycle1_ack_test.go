package gossip

import (
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func newBH2LimitedNode(t *testing.T, key *ec.PrivateKey, inboxLimit int64, options capbox.Options,
	feeds capbox.FeedOptions,
) *bh2HomeNode {
	t.Helper()
	base := newBackupHomeMeshNode(t, key, inboxLimit)
	boxes, err := capbox.Open(filepath.Join(t.TempDir(), "capbox"), options)
	if err != nil {
		t.Fatal(err)
	}
	boxes.SetFeeds(feeds)
	boxes.SetSink(bh2MessageSink{store: base.store, origin: base.identity})
	base.manager.SetCapboxStore(boxes)
	t.Cleanup(func() { _ = boxes.Close() })
	return &bh2HomeNode{backupHomeMeshNode: base, boxes: boxes}
}

func TestHomeCopyRefusalRetriesAfterCapacityFreedWithoutDisconnect(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{MaxBoxesPerOwner: 2}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{MaxBoxesPerOwner: 1}, capbox.FeedOptions{})
	source.manager.homeCopyAck.retryBase = 25 * time.Millisecond
	owner := keys[2]
	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, owner, homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{source, target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target.backupHomeMeshNode, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	// Cycle 2 (D5): statuses first, then deadlines instead of fixed sleeps.
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)

	first, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		queues, listErr := target.boxes.List(record.Member)
		return listErr == nil && len(queues) == 1 && queues[0].ID == first.ID &&
			len(owedHomeCopyIDs(source.manager, target.identity, setupItemFor(second.ID))) == 1
	})
	if queues, err := target.boxes.List(record.Member); err != nil || len(queues) != 1 || queues[0].ID != first.ID {
		t.Fatalf("target before capacity freed = %+v err=%v", queues, err)
	}
	assertRefusalKeepsDebt(t, source.manager, target.identity, setupItemFor(second.ID))
	if applied, err := target.boxes.ApplyHomeSetup(capbox.HomeSetupCopy{
		ID: first.ID, Kind: capbox.KindQueue, Owner: record.Member, Version: 2, Deleted: true,
		EgressFloor: envelope.EgressPublicOK,
	}); err != nil || !applied {
		t.Fatalf("free target capacity: applied=%v err=%v", applied, err)
	}
	if err := target.boxes.SetHomeSetupDeleteHomes(record.Member, first.ID, homes, []string{target.identity}); err != nil {
		t.Fatal(err)
	}
	if err := target.boxes.AcknowledgeHomeSetupDelete(record.Member, first.ID, source.identity, homes,
		[]string{target.identity}); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 10*time.Second, func() bool {
		queues, listErr := target.boxes.List(record.Member)
		return listErr == nil && len(queues) == 1 && queues[0].ID == second.ID
	})
	queues, err := target.boxes.List(record.Member)
	if err != nil || len(queues) != 1 || queues[0].ID != second.ID {
		t.Fatalf("refused setup was not retried while connected: queues=%+v err=%v", queues, err)
	}
	if err := source.boxes.Revoke(record.Member, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{}); !errors.Is(err, capbox.ErrBoxLimit) {
		t.Fatalf("pending delete did not count against cap: %v", err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		deleteItems := 0
		err := source.boxes.ForEachHomeSetup(record.Member, func(copy capbox.HomeSetupCopy) error {
			if copy.Deleted {
				deleteItems++
			}
			return nil
		})
		return err == nil && deleteItems == 0
	})
	deleteItems := 0
	if err := source.boxes.ForEachHomeSetup(record.Member, func(copy capbox.HomeSetupCopy) error {
		if copy.Deleted {
			deleteItems++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if deleteItems != 0 {
		t.Fatalf("acknowledged setup delete items = %d, want 0", deleteItems)
	}
}

func TestHomeCopyQueueQuotaRetriesAfterCapacityFreedWithoutDisconnect(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 1, capbox.Options{}, capbox.FeedOptions{})
	source.manager.homeCopyAck.retryBase = 25 * time.Millisecond
	owner := keys[2]
	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, owner, homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{source, target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target.backupHomeMeshNode, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	// Cycle 2 (D5): statuses first, then deadlines instead of fixed sleeps.
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)
	queue, secret, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := source.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: secret, Body: []byte("one")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := source.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: secret, Body: []byte("two")})
	if err != nil {
		t.Fatal(err)
	}
	secondItem := func(debt homeCopyDebt) bool {
		return debt.family == HomeCopyQueueData && debt.key == second.MessageID
	}
	waitForMesh(t, 5*time.Second, func() bool {
		messages, listErr := target.store.List(record.Member, "queue")
		return listErr == nil && len(messages) == 1 && messages[0].MessageID == first.MessageID &&
			len(owedHomeCopyIDs(source.manager, target.identity, secondItem)) == 1
	})
	if messages, err := target.store.List(record.Member, "queue"); err != nil || len(messages) != 1 || messages[0].MessageID != first.MessageID {
		t.Fatalf("target before queue capacity freed = %+v err=%v", messages, err)
	}
	assertRefusalKeepsDebt(t, source.manager, target.identity, secondItem)
	if _, err := target.store.Acknowledge(record.Member, []string{first.MessageID}); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 10*time.Second, func() bool {
		messages, listErr := target.store.List(record.Member, "queue")
		return listErr == nil && len(messages) == 1 && messages[0].MessageID == second.MessageID
	})
	messages, err := target.store.List(record.Member, "queue")
	if err != nil || len(messages) != 1 || messages[0].MessageID != second.MessageID {
		t.Fatalf("refused queue data was not retried: messages=%+v err=%v", messages, err)
	}
}

func TestHomeCopyFeedSetupRetriesAfterCapacityFreedWithoutDisconnect(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{MaxFeedsPerOwner: 2})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{MaxFeedsPerOwner: 1})
	source.manager.homeCopyAck.retryBase = 25 * time.Millisecond
	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, keys[2], homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{source, target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target.backupHomeMeshNode, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	// Cycle 2 (D4, D5): wait for both statuses instead of racing the
	// handshake, then poll with deadlines rather than sleeping on the backoff.
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)
	first, err := source.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := source.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		feeds, listErr := target.boxes.ListFeeds(record.Member)
		return listErr == nil && len(feeds) == 1 && feeds[0].ID == first.ID &&
			len(owedHomeCopyIDs(source.manager, target.identity, setupItemFor(second.ID))) == 1
	})
	if feeds, err := target.boxes.ListFeeds(record.Member); err != nil || len(feeds) != 1 || feeds[0].ID != first.ID {
		t.Fatalf("target before feed capacity freed = %+v err=%v", feeds, err)
	}
	if !source.manager.homeCopyAckForPeer(target.identity) {
		t.Fatal("the refused feed setup is not owed before capacity is freed")
	}
	assertRefusalKeepsDebt(t, source.manager, target.identity, setupItemFor(second.ID))
	if applied, err := target.boxes.ApplyHomeSetup(capbox.HomeSetupCopy{
		ID: first.ID, Kind: capbox.KindFeed, Owner: record.Member, Version: 2, Deleted: true,
		EgressFloor: envelope.EgressPublicOK,
	}); err != nil || !applied {
		t.Fatalf("free feed capacity: applied=%v err=%v", applied, err)
	}
	if err := target.boxes.SetHomeSetupDeleteHomes(record.Member, first.ID, homes, []string{target.identity}); err != nil {
		t.Fatal(err)
	}
	if err := target.boxes.AcknowledgeHomeSetupDelete(record.Member, first.ID, source.identity, homes,
		[]string{target.identity}); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 10*time.Second, func() bool {
		feeds, listErr := target.boxes.ListFeeds(record.Member)
		return listErr == nil && len(feeds) == 1 && feeds[0].ID == second.ID
	})
	feeds, err := target.boxes.ListFeeds(record.Member)
	if err != nil || len(feeds) != 1 || feeds[0].ID != second.ID {
		t.Fatalf("refused feed setup was not retried: feeds=%+v err=%v", feeds, err)
	}
}

func TestOlderHomePeerClearsDebtAfterSuccessfulWrite(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, keys[2], homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{source, target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	kept, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Cycle 2 (D3): a queue purged while the co-home is away leaves a delete
	// marker that the older co-home's successful catch-up write must retire.
	gone, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := source.boxes.Revoke(record.Member, gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := source.boxes.List(record.Member); err != nil {
		t.Fatal(err)
	}
	if pendingDeleteMarkers(t, source.boxes, record.Member) != 1 {
		t.Fatal("the purged queue left no pending delete marker")
	}
	target.manager.homeCopyAck.statusVersion = privateHomeProtocolVersion
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target.backupHomeMeshNode, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	source.manager.mu.Lock()
	source.manager.peers[target.identity].privateHomeVersion = 1
	source.manager.mu.Unlock()
	waitForHomeVersion(t, source.manager, target.identity, privateHomeProtocolVersion)
	source.manager.markHomePeerOwed(record.Member, target.identity, envelope.EgressPublicOK)
	source.manager.ResyncPrivateHomes()
	source.manager.homePeerMu.RLock()
	owed := source.manager.homePeerIsOwedLocked(target.identity)
	source.manager.homePeerMu.RUnlock()
	if owed || source.manager.homeCopyAckForPeer(target.identity) {
		t.Fatal("older peer retained acknowledgement debt after successful catch-up write")
	}
	if got := pendingDeleteMarkers(t, source.boxes, record.Member); got != 0 {
		t.Fatalf("delete markers pending after a successful write to the older co-home = %d, want 0", got)
	}
	waitForMesh(t, 5*time.Second, func() bool { return queueHeld(t, target.boxes, record.Member, kept.ID) })
}
