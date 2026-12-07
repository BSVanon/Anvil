package gossip

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/relay"
)

// mfService stands in for the public internet: it answers every outbound push
// and relay call and records the URLs it was asked for.
type mfService struct {
	mu   sync.Mutex
	urls []string
}

func (s *mfService) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	s.mu.Lock()
	s.urls = append(s.urls, req.URL.String())
	s.mu.Unlock()
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
}

func (s *mfService) saw(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, url := range s.urls {
		if strings.HasPrefix(url, prefix) {
			return true
		}
	}
	return false
}

// MF-R2b part 1. An owner's queue, feed, pool claim, push registration and
// relay destination live on node A, whose co-home is H. B is a connected mesh
// peer the owner never named. The only thing the mesh may carry is the named
// home copy to H, and even that carries no plaintext secret. B must be sent
// none of it and must store none of it.
//
// Guard covered: homeCopyTargets (home_copy_send.go) limits a live home copy
// to the owner's named homes. Mutation proved in the claim list.
func TestMeshCarriesQueueFeedClaimPushRelayToNoUnnamedPeer(t *testing.T) {
	service := &mfService{}
	netguard.SetRoundTripperForTest(t, service)

	keys := backupHomeKeys(t, 4)
	a := newBH2HomeNode(t, 0, keys)
	h := newBH2HomeNode(t, 1, keys)
	b := newBH2HomeNode(t, 2, keys)
	owner := keys[3]
	record := signedExpiringHomeRecord(t, owner, sortedHomes(a.identity, h.identity), time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{a, h} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	frames := recordFrames(a.manager)
	var envelopesAtB int
	var envelopeMu sync.Mutex
	b.manager.SetOnEnvelopeHook(func(*envelope.Envelope) {
		envelopeMu.Lock()
		envelopesAtB++
		envelopeMu.Unlock()
	})

	server := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, h.backupHomeMeshNode, server)
	connectBackupNode(t, b.backupHomeMeshNode, server)
	waitForBackupPeerState(t, a.manager, h.identity, true)
	waitForBackupPeerState(t, a.manager, b.identity, true)
	waitForHomeVersion(t, a.manager, h.identity, privateHomeCopyAckVersion)
	a.manager.BroadcastHomeRecord(record)

	// Push registration: the endpoint is a capability URL.
	const pushEndpoint = "https://93.184.216.34/push/mf-endpoint-capability"
	pushStore, err := push.Open(t.TempDir(), push.Limits{MaxPerOwner: 4, MaxTotal: 8})
	if err != nil {
		t.Fatal(err)
	}
	hub := push.NewHub(pushStore, push.Options{Window: 20 * time.Millisecond})
	t.Cleanup(func() { _ = hub.Close() })
	a.boxes.SetArrivalHook(func(queueID, arrivedOwner string) { hub.QueueArrival(arrivedOwner, queueID) })

	// Queue send.
	queue, queueSecret, err := a.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := pushStore.Put(push.Subscription{
		Owner: record.Member, DeviceID: "phone", Endpoint: pushEndpoint,
		Scope: push.Scope{Kind: push.ScopeQueue, Name: queue.ID},
	}); err != nil {
		t.Fatal(err)
	}
	const queueBody = "mf-queue-body-plain"
	if _, err := a.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: queueSecret, Body: []byte(queueBody)}); err != nil {
		t.Fatal(err)
	}

	// Feed post and a reader secret.
	feed, err := a.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, readerSecret, err := a.boxes.IssueMember(record.Member, feed.ID)
	if err != nil {
		t.Fatal(err)
	}
	const feedBody = "mf-feed-body-plain"
	if _, err := a.boxes.PostToFeed(record.Member, feed.ID, []byte(feedBody)); err != nil {
		t.Fatal(err)
	}

	// Pool claim.
	pool, err := a.boxes.CreatePool(record.Member)
	if err != nil {
		t.Fatal(err)
	}
	const poolItem = "mf-pool-item-plain"
	if _, err := a.boxes.PublishItems(record.Member, pool.ID, [][]byte{[]byte(poolItem)}); err != nil {
		t.Fatal(err)
	}
	const claimClient = "198.51.100.77"
	claim, err := a.boxes.Claim(capbox.ClaimRequest{Pool: pool.ID, Capability: queueSecret, Client: claimClient})
	if err != nil || string(claim.Item) != poolItem {
		t.Fatalf("claim = %+v, %v", claim, err)
	}

	// Relay: a body to a destination queue on another node.
	const relayDestination = "https://93.184.216.35/q/00112233445566778899aabbccddeeff"
	relayer := relay.New(relay.Options{MaxBodyBytes: 1 << 16})
	const relayBody = "mf-relay-body-plain"
	if _, err := relayer.Forward(context.Background(), relay.Request{
		Destination: relayDestination, Body: []byte(relayBody), ContentType: "application/octet-stream",
	}); err != nil {
		t.Fatal(err)
	}

	// Each flow really ran on A.
	waitForMesh(t, 5*time.Second, func() bool { return service.saw(pushEndpoint) })
	if !service.saw(relayDestination) {
		t.Fatal("the relay never reached its destination")
	}

	// The named home received the copies (the control: the mesh path works).
	waitForMesh(t, 5*time.Second, func() bool {
		queues, _ := h.boxes.List(record.Member)
		feeds, _ := h.boxes.ListFeeds(record.Member)
		return len(queues) == 1 && len(feeds) == 1 && h.store.Count() == 1
	})
	for _, kind := range []string{HomeCopyQueueSetup, HomeCopyFeedSetup, HomeCopyQueueData, HomeCopyFeedData} {
		if !containsFamily(frames.to(h.identity), kind) {
			t.Fatalf("named home was sent no %s frame", kind)
		}
	}
	time.Sleep(300 * time.Millisecond) // let a late leak, if any, arrive

	// No frame to any peer, the named home included, carries a plaintext
	// secret, a destination, or a body that was never copied in the clear.
	for _, identity := range []string{h.identity, b.identity} {
		for _, frame := range frames.containing(identity, queueSecret, readerSecret, claimClient, pushEndpoint,
			"mf-endpoint-capability", relayDestination, "00112233445566778899aabbccddeeff", relayBody, poolItem) {
			t.Fatalf("a %s frame to %s carried secret material: %.200s", frame.kind, truncate(identity), frame.raw)
		}
	}

	// The unnamed peer B was sent nothing of the owner's, and stored nothing.
	if got := frames.containing(b.identity, record.Member, queue.ID, feed.ID, pool.ID); len(got) != 0 {
		t.Fatalf("unnamed peer was sent %d frames naming the owner's boxes: %.300s", len(got), got[0].raw)
	}
	for _, kind := range []MessageType{MsgHomeCopy, MsgHomeClaim, MsgForward} {
		if got := frames.kinds(b.identity, kind); got != 0 {
			t.Fatalf("unnamed peer was sent %d %s frames", got, kind)
		}
	}
	if queues, _ := b.boxes.List(record.Member); len(queues) != 0 {
		t.Fatalf("unnamed peer stored %d queues", len(queues))
	}
	if feeds, _ := b.boxes.ListFeeds(record.Member); len(feeds) != 0 {
		t.Fatalf("unnamed peer stored %d feeds", len(feeds))
	}
	if posts, _, _ := b.boxes.FeedPosts(feed.ID, 0); len(posts) != 0 {
		t.Fatalf("unnamed peer stored %d feed posts", len(posts))
	}
	if pools, _ := b.boxes.ListPools(record.Member); len(pools) != 0 {
		t.Fatalf("unnamed peer stored %d pools", len(pools))
	}
	if b.store.Count() != 0 {
		t.Fatalf("unnamed peer stored %d messages", b.store.Count())
	}
	if _, found, _ := b.registry.Current(record.Member); found {
		t.Fatal("unnamed peer stored the owner's home claim")
	}
	envelopeMu.Lock()
	defer envelopeMu.Unlock()
	if envelopesAtB != 0 {
		t.Fatalf("unnamed peer received %d envelopes", envelopesAtB)
	}
}

func containsFamily(frames []mfFrame, family string) bool {
	for _, frame := range frames {
		if frame.kind == MsgHomeCopy && strings.Contains(frame.raw, `"family":"`+family+`"`) {
			return true
		}
	}
	return false
}
