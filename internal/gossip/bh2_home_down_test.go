package gossip

import (
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type bh2HomeNode struct {
	*backupHomeMeshNode
	boxes *capbox.Store
}

type bh2MessageSink struct {
	store  *messaging.Store
	origin string
}

func (s bh2MessageSink) Deliver(recipient, messageBox, sender string, body []byte, toll *capbox.TollReceipt) (string, error) {
	var receipt *messaging.TollReceipt
	if toll != nil {
		converted := messaging.TollReceipt(*toll)
		receipt = &converted
	}
	id, err := s.store.SendWithToll(&messaging.Message{
		Sender: sender, Recipient: recipient, MessageBox: messageBox, Body: string(body),
	}, s.origin, receipt)
	if errors.Is(err, messaging.ErrPairQuota) || errors.Is(err, messaging.ErrInboxQuota) || errors.Is(err, messaging.ErrStoreFull) {
		return "", capbox.ErrSinkFull
	}
	return id, err
}

func (s bh2MessageSink) Usage(sender, recipient string) (int64, int64, error) {
	return s.store.PairUsage(sender, recipient)
}

func newBH2HomeNode(t *testing.T, keyIndex int, keys []*ec.PrivateKey) *bh2HomeNode {
	t.Helper()
	base := newBackupHomeMeshNode(t, keys[keyIndex], 0)
	boxes, err := capbox.Open(filepath.Join(t.TempDir(), "capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	boxes.SetFeeds(capbox.FeedOptions{})
	boxes.SetSink(bh2MessageSink{store: base.store, origin: base.identity})
	base.manager.SetCapboxStore(boxes)
	t.Cleanup(func() { _ = boxes.Close() })
	return &bh2HomeNode{backupHomeMeshNode: base, boxes: boxes}
}

func (n *bh2HomeNode) restartBH2Manager(t *testing.T) {
	t.Helper()
	n.restartManager(t)
	n.manager.SetCapboxStore(n.boxes)
}

func TestBackupHomesQueueAndFeedSurviveHomeDownAndClearEverywhere(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	a := newBH2HomeNode(t, 0, keys)
	b := newBH2HomeNode(t, 1, keys)
	c := newBH2HomeNode(t, 2, keys)
	owner := keys[3]
	homes := []string{a.identity, b.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, owner, homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{a, b} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}

	var frameMu sync.Mutex
	thirdHomeFrames := 0
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		if identity != c.identity {
			return
		}
		decoded, err := Decode(payload)
		if err == nil && decoded.Type == MsgHomeCopy {
			frameMu.Lock()
			thirdHomeFrames++
			frameMu.Unlock()
		}
	}
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, c.backupHomeMeshNode, serverB)
	waitForBackupPeerState(t, b.manager, c.identity, true)
	b.manager.BroadcastHomeRecord(record)
	a.manager.Stop()

	queue, queueSecret, err := b.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	queueReceipt, err := b.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: queueSecret, Body: []byte("opaque-queue")})
	if err != nil {
		t.Fatal(err)
	}
	feed, err := b.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, readerSecret, err := b.boxes.IssueMember(record.Member, feed.ID)
	if err != nil {
		t.Fatal(err)
	}
	post, err := b.boxes.PostToFeed(record.Member, feed.ID, []byte("opaque-feed"))
	if err != nil {
		t.Fatal(err)
	}
	if got := b.store.Count(); got != 1 {
		t.Fatalf("B queue messages = %d, want 1", got)
	}
	if posts, _, err := b.boxes.FeedPosts(feed.ID, 0); err != nil || len(posts) != 1 || posts[0].ID != post.ID {
		t.Fatalf("B feed posts = %+v err=%v", posts, err)
	}

	a.restartBH2Manager(t)
	connectBackupNode(t, a.backupHomeMeshNode, serverB)
	if !waitBH2(t, func() bool {
		queues, _ := a.boxes.List(record.Member)
		feeds, _ := a.boxes.ListFeeds(record.Member)
		posts, _, _ := a.boxes.FeedPosts(feed.ID, 0)
		return len(queues) == 1 && queues[0].ID == queue.ID && len(feeds) == 1 &&
			len(posts) == 1 && posts[0].ID == post.ID && a.store.Count() == 1
	}) {
		queues, queueErr := a.boxes.List(record.Member)
		feeds, feedErr := a.boxes.ListFeeds(record.Member)
		posts, _, postErr := a.boxes.FeedPosts(feed.ID, 0)
		t.Fatalf("A catch-up queues=%+v/%v feeds=%+v/%v posts=%+v/%v messages=%d", queues, queueErr, feeds, feedErr, posts, postErr, a.store.Count())
	}
	if err := a.boxes.FeedAuthorize(feed.ID, readerSecret); err != nil {
		t.Fatalf("reader secret at A: %v", err)
	}

	_, entries, err := a.store.AcknowledgeEntries(record.Member, []string{queueReceipt.MessageID}, a.identity)
	if err != nil {
		t.Fatal(err)
	}
	a.manager.BroadcastHomeAck(record.Member, entries)
	if !waitBH2(t, func() bool { return b.store.Count() == 0 }) {
		t.Fatal("queue acknowledgement at A did not clear B")
	}
	if err := a.boxes.DeleteFeedPost(record.Member, feed.ID, post.ID); err != nil {
		t.Fatal(err)
	}
	if !waitBH2(t, func() bool {
		posts, _, err := b.boxes.FeedPosts(feed.ID, 0)
		return err == nil && len(posts) == 0
	}) {
		t.Fatal("feed deletion at A did not clear B")
	}

	if _, err := a.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: queueSecret, Body: []byte("failover-send")}); err != nil {
		t.Fatalf("same queue capability failed at A: %v", err)
	}
	if queues, _ := c.boxes.List(record.Member); len(queues) != 0 || c.store.Count() != 0 {
		t.Fatalf("unnamed home stored queues=%d messages=%d", len(queues), c.store.Count())
	}
	if feeds, _ := c.boxes.ListFeeds(record.Member); len(feeds) != 0 {
		t.Fatalf("unnamed home stored feeds=%d", len(feeds))
	}
	frameMu.Lock()
	defer frameMu.Unlock()
	if thirdHomeFrames != 0 {
		t.Fatalf("unnamed home received %d home-copy frames", thirdHomeFrames)
	}
}

func TestBackupHomeQueueRevokeWhileHomeDown(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	a := newBH2HomeNode(t, 0, keys)
	b := newBH2HomeNode(t, 1, keys)
	homes := []string{a.identity, b.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, keys[2], homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{a, b} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	queue, secret, err := b.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a.backupHomeMeshNode, serverB)
	if !waitBH2(t, func() bool {
		queues, _ := a.boxes.List(record.Member)
		return len(queues) == 1 && queues[0].ID == queue.ID
	}) {
		t.Fatal("A did not receive initial queue setup")
	}
	a.manager.Stop()
	waitForBackupPeerState(t, b.manager, a.identity, false)
	if err := b.boxes.Revoke(record.Member, queue.ID); err != nil {
		t.Fatal(err)
	}
	a.restartBH2Manager(t)
	connectBackupNode(t, a.backupHomeMeshNode, serverB)
	if !waitBH2(t, func() bool {
		revoked := false
		_ = a.boxes.ForEachHomeSetup(record.Member, func(copy capbox.HomeSetupCopy) error {
			if copy.ID == queue.ID && (copy.Deleted || copy.RevokedAt != 0) {
				revoked = true
			}
			return nil
		})
		return revoked
	}) {
		t.Fatal("A did not receive queue revocation after reconnect")
	}
	if _, err := a.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: secret, Body: []byte("refused")}); !errors.Is(err, capbox.ErrRefused) {
		t.Fatalf("old secret after reconnect = %v, want refused", err)
	}
}

func waitBH2(t *testing.T, ready func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return ready()
}
