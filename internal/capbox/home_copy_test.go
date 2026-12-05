package capbox

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestHomeQueueSetupCopiesHashesVersionsAndNotSuspension(t *testing.T) {
	owner := testOwner(t)
	source := newHarness(t, Options{})
	target := newHarness(t, Options{})
	var setups []HomeSetupCopy
	source.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil {
			setups = append(setups, *event.Setup)
		}
	})
	view, firstSecret := source.create(t, owner, QueueOptions{})
	if len(setups) != 1 || setups[0].Version != 1 {
		t.Fatalf("create setup = %+v", setups)
	}
	raw, _ := json.Marshal(setups[0])
	if strings.Contains(string(raw), firstSecret) {
		t.Fatal("setup copy carried the plaintext queue secret")
	}
	if applied, err := target.store.ApplyHomeSetup(setups[0]); err != nil || !applied {
		t.Fatalf("apply create: applied=%t err=%v", applied, err)
	}
	equalHigh := setups[0]
	equalHigh.MessageBox = "zz"
	if applied, err := target.store.ApplyHomeSetup(equalHigh); err != nil || !applied {
		t.Fatalf("equal-version deterministic winner applied=%t err=%v", applied, err)
	}
	equalLow := setups[0]
	equalLow.MessageBox = "aa"
	if applied, err := target.store.ApplyHomeSetup(equalLow); err != nil || applied {
		t.Fatalf("equal-version loser applied=%t err=%v", applied, err)
	}
	if err := target.send(view.ID, firstSecret, "first"); err != nil {
		t.Fatalf("copied secret refused: %v", err)
	}

	beforeSuspend := len(setups)
	if err := source.store.SuspendBox(view.ID); err != nil {
		t.Fatal(err)
	}
	if len(setups) != beforeSuspend {
		t.Fatal("operator suspension was copied")
	}
	if err := target.send(view.ID, firstSecret, "still-local-policy"); err != nil {
		t.Fatalf("source suspension affected target: %v", err)
	}
	if err := source.store.ResumeBox(view.ID); err != nil {
		t.Fatal(err)
	}

	secondSecret, _, err := source.store.Rotate(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	rotated := setups[len(setups)-1]
	if applied, err := target.store.ApplyHomeSetup(rotated); err != nil || !applied {
		t.Fatalf("apply rotate: applied=%t err=%v", applied, err)
	}
	if err := source.store.Revoke(owner, view.ID); err != nil {
		t.Fatal(err)
	}
	revoked := setups[len(setups)-1]
	if applied, err := target.store.ApplyHomeSetup(revoked); err != nil || !applied {
		t.Fatalf("apply revoke: applied=%t err=%v", applied, err)
	}
	if applied, err := target.store.ApplyHomeSetup(rotated); err != nil || applied {
		t.Fatalf("stale rotate applied=%t err=%v", applied, err)
	}
	for _, secret := range []string{firstSecret, secondSecret} {
		if err := target.send(view.ID, secret, "refused"); !errors.Is(err, ErrRefused) {
			t.Fatalf("revoked secret accepted: %v", err)
		}
	}
}

func TestHomeFeedSetupPostsAndDeletesKeepIDs(t *testing.T) {
	owner := testOwner(t)
	source := feedHarness(t, FeedOptions{})
	target := feedHarness(t, FeedOptions{})
	var events []HomeEvent
	source.store.SetHomeHook(func(event HomeEvent) { events = append(events, event) })
	feed, err := source.store.CreateFeed(owner, FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := target.store.ApplyHomeSetup(*events[len(events)-1].Setup); err != nil || !applied {
		t.Fatalf("apply feed create: applied=%t err=%v", applied, err)
	}
	_, memberSecret, err := source.store.IssueMember(owner, feed.ID)
	if err != nil {
		t.Fatal(err)
	}
	memberSetup := *events[len(events)-1].Setup
	raw, _ := json.Marshal(memberSetup)
	if strings.Contains(string(raw), memberSecret) {
		t.Fatal("setup copy carried the plaintext member secret")
	}
	if applied, err := target.store.ApplyHomeSetup(memberSetup); err != nil || !applied {
		t.Fatalf("apply member setup: applied=%t err=%v", applied, err)
	}
	if err := target.store.FeedAuthorize(feed.ID, memberSecret); err != nil {
		t.Fatalf("copied member secret refused: %v", err)
	}

	post, err := source.store.PostToFeed(owner, feed.ID, []byte("opaque-post"))
	if err != nil {
		t.Fatal(err)
	}
	data := *events[len(events)-1].Feed
	if applied, err := target.store.ApplyHomeFeedCopy(data); err != nil || !applied {
		t.Fatalf("apply post: applied=%t err=%v", applied, err)
	}
	posts, _, err := target.store.FeedPosts(feed.ID, 0)
	if err != nil || len(posts) != 1 || posts[0].ID != post.ID {
		t.Fatalf("target posts = %+v err=%v", posts, err)
	}
	if err := source.store.DeleteFeedPost(owner, feed.ID, post.ID); err != nil {
		t.Fatal(err)
	}
	deleted := *events[len(events)-1].Feed
	if applied, err := target.store.ApplyHomeFeedCopy(deleted); err != nil || !applied {
		t.Fatalf("apply delete: applied=%t err=%v", applied, err)
	}
	posts, _, err = target.store.FeedPosts(feed.ID, 0)
	if err != nil || len(posts) != 0 {
		t.Fatalf("target posts after delete = %+v err=%v", posts, err)
	}
	if applied, err := target.store.ApplyHomeFeedCopy(data); err != nil || applied {
		t.Fatalf("deleted post resurrected: applied=%t err=%v", applied, err)
	}
}

func TestHomeSetupCopiesCountAgainstLocalOwnerCaps(t *testing.T) {
	owner := testOwner(t)
	source := newHarness(t, Options{MaxBoxesPerOwner: 2})
	target := newHarness(t, Options{MaxBoxesPerOwner: 1})
	var setups []HomeSetupCopy
	source.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil {
			setups = append(setups, *event.Setup)
		}
	})
	source.create(t, owner, QueueOptions{})
	source.create(t, owner, QueueOptions{})
	if applied, err := target.store.ApplyHomeSetup(setups[0]); err != nil || !applied {
		t.Fatalf("first setup applied=%t err=%v", applied, err)
	}
	if applied, err := target.store.ApplyHomeSetup(setups[1]); !errors.Is(err, ErrBoxLimit) || applied {
		t.Fatalf("over-cap setup applied=%t err=%v", applied, err)
	}
}
