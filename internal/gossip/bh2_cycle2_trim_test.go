package gossip

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// connectBH2Triangle applies record at a, b and c and connects every pair.
func connectBH2Triangle(t *testing.T, a, b, c *bh2HomeNode, record messaging.PrivateHomeRecord) {
	t.Helper()
	nodes := []*bh2HomeNode{a, b, c}
	for _, node := range nodes {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	serverA := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(serverA.Close)
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, b.backupHomeMeshNode, serverA)
	connectBackupNode(t, c.backupHomeMeshNode, serverA)
	connectBackupNode(t, c.backupHomeMeshNode, serverB)
	for _, node := range nodes {
		for _, other := range nodes {
			if node != other {
				waitForBackupPeerState(t, node.manager, other.identity, true)
				waitForHomeVersion(t, node.manager, other.identity, privateHomeCopyAckVersion)
			}
		}
	}
}

func bh2HomesSettled(nodes ...*bh2HomeNode) bool {
	for _, node := range nodes {
		if !homeWorkersIdle(node.manager) {
			return false
		}
		for _, other := range nodes {
			if node != other && node.manager.homeCopyAckForPeer(other.identity) {
				return false
			}
		}
	}
	return true
}

func feedPostBodies(t *testing.T, boxes *capbox.Store, owner, feed string) []string {
	t.Helper()
	var bodies []string
	if err := boxes.ForEachHomeFeedCopy(owner, func(copy capbox.HomeFeedCopy) error {
		if copy.Feed == feed && copy.Post != nil {
			bodies = append(bodies, copy.Post.Ciphertext)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return bodies
}

// D2: a copy trimmed on arrival is acknowledged as applied and never
// forwarded, so it cannot circulate around three homes.
func TestTrimmedHomeFeedCopyIsAcknowledgedAndNeverForwarded(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	feeds := capbox.FeedOptions{MaxPostsPerFeed: 1}
	a := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, feeds)
	b := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, feeds)
	c := newBH2LimitedNode(t, keys[2], 0, capbox.Options{}, feeds)
	frames := []*homeFrameCounter{countHomeFrames(a.manager), countHomeFrames(b.manager), countHomeFrames(c.manager)}
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(a.identity, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Triangle(t, a, b, c, record)

	feed, err := a.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.boxes.PostToFeed(record.Member, feed.ID, []byte("old")); err != nil {
		t.Fatal(err)
	}
	var oldFrame []byte
	if err := a.boxes.ForEachHomeFeedCopy(record.Member, func(copy capbox.HomeFeedCopy) error {
		raw, marshalErr := json.Marshal(homeFeedWire{Feed: copy, EgressFloor: copy.EgressFloor})
		if marshalErr != nil {
			return marshalErr
		}
		oldFrame, marshalErr = json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyFeedData, Data: raw}}})
		return marshalErr
	}); err != nil || oldFrame == nil {
		t.Fatalf("capture old post frame: %v", err)
	}
	if _, err := a.boxes.PostToFeed(record.Member, feed.ID, []byte("new")); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		for _, node := range []*bh2HomeNode{a, b, c} {
			bodies := feedPostBodies(t, node.boxes, record.Member, feed.ID)
			if len(bodies) != 1 || bodies[0] != "new" {
				return false
			}
		}
		return bh2HomesSettled(a, b, c)
	})

	copiesBefore := frames[0].count("*", string(MsgHomeCopy)) + frames[1].count("*", string(MsgHomeCopy)) +
		frames[2].count("*", string(MsgHomeCopy))
	acksBefore := frames[1].count(a.identity, string(MsgHomeCopyAck))
	forwardsBefore := frames[1].count("*", string(MsgHomeCopy))
	if err := b.manager.onHomeCopy(a.identity, oldFrame); err != nil {
		t.Fatal(err)
	}
	// The receipt path forwards synchronously, so its frames are counted now.
	if got := frames[1].count(a.identity, string(MsgHomeCopyAck)) - acksBefore; got != 1 {
		t.Fatalf("acknowledgements for the trimmed copy = %d, want 1", got)
	}
	if got := frames[1].count("*", string(MsgHomeCopy)) - forwardsBefore; got != 0 {
		t.Fatalf("the receiving home forwarded the trimmed copy in %d frames", got)
	}
	// Give any forwarded copy time to travel the ring before counting it.
	time.Sleep(200 * time.Millisecond)
	copiesAfter := frames[0].count("*", string(MsgHomeCopy)) + frames[1].count("*", string(MsgHomeCopy)) +
		frames[2].count("*", string(MsgHomeCopy))
	if copiesAfter != copiesBefore {
		t.Fatalf("home-copy frames after one trimmed copy = %d, want 0 (acknowledgement only)", copiesAfter-copiesBefore)
	}
	if bodies := feedPostBodies(t, b.boxes, record.Member, feed.ID); len(bodies) != 1 || bodies[0] != "new" {
		t.Fatalf("receiving home posts = %v, want only the newest", bodies)
	}
}
