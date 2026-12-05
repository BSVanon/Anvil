package capbox

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// D12 (F10): two homes that accept a post at the same clock reading mint
// different post IDs, and the ordering the feed reads depend on holds: a
// home's IDs strictly increase in posting order, and a post made at time T
// has a sequence at or above SeqSince(T).
func TestPostIDsDifferAcrossHomesAtTheSameClockReading(t *testing.T) {
	owner := testOwner(t)
	a := newHarness(t, Options{})
	b := newHarness(t, Options{})
	a.store.SetFeeds(FeedOptions{})
	b.store.SetFeeds(FeedOptions{})
	feed, err := a.store.CreateFeed(owner, FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var setup HomeSetupCopy
	if err := a.store.ForEachHomeSetup(owner, func(copy HomeSetupCopy) error {
		setup = copy
		return nil
	}); err != nil || setup.ID != feed.ID {
		t.Fatalf("feed setup snapshot: %+v err=%v", setup, err)
	}
	if applied, err := b.store.ApplyHomeSetup(setup); err != nil || !applied {
		t.Fatalf("apply feed setup at b: applied=%t err=%v", applied, err)
	}

	fromA, err := a.store.PostToFeed(owner, feed.ID, []byte("from-a"))
	if err != nil {
		t.Fatal(err)
	}
	fromB, err := b.store.PostToFeed(owner, feed.ID, []byte("from-b"))
	if err != nil {
		t.Fatal(err)
	}
	if fromA.ID == fromB.ID {
		t.Fatalf("two homes minted the same post ID %s at the same clock reading", fromA.ID)
	}
	secondA, err := a.store.PostToFeed(owner, feed.ID, []byte("from-a-again"))
	if err != nil {
		t.Fatal(err)
	}
	a.clock.Advance(time.Second)
	thirdA, err := a.store.PostToFeed(owner, feed.ID, []byte("from-a-later"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]FeedPost{{fromA, secondA}, {secondA, thirdA}} {
		if pair[0].ID >= pair[1].ID {
			t.Fatalf("post IDs do not increase in posting order: %s then %s", pair[0].ID, pair[1].ID)
		}
	}
	for _, post := range []FeedPost{fromA, fromB, secondA, thirdA} {
		seqAfter, ok := SeqAfter(post.ID)
		if !ok || seqAfter-1 < SeqSince(post.Time) {
			t.Fatalf("post %s (time %d) sorts before SeqSince of its own time", post.ID, post.Time)
		}
	}
	copy := HomeFeedCopy{Owner: owner, Feed: feed.ID, Post: &fromA, EgressFloor: envelope.EgressPublicOK}
	if applied, err := b.store.ApplyHomeFeedCopy(copy); err != nil || !applied {
		t.Fatalf("the other home's post was refused: applied=%t err=%v", applied, err)
	}
	if posts, _, err := b.store.FeedPosts(feed.ID, 0); err != nil || len(posts) != 2 {
		t.Fatalf("posts at b = %+v err=%v, want both", posts, err)
	}
}
