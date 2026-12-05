package capbox

import (
	"reflect"
	"testing"
)

type homeFeedFixture struct {
	owner  string
	feed   FeedView
	source *harness
	target *harness
	events []HomeEvent
}

func newHomeFeedFixture(t *testing.T, options FeedOptions) *homeFeedFixture {
	t.Helper()
	f := &homeFeedFixture{owner: testOwner(t), source: feedHarness(t, options), target: feedHarness(t, options)}
	f.source.store.SetHomeHook(func(event HomeEvent) { f.events = append(f.events, event) })
	feed, err := f.source.store.CreateFeed(f.owner, FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.feed = feed
	if applied, err := f.target.store.ApplyHomeSetup(*f.events[0].Setup); err != nil || !applied {
		t.Fatalf("apply feed setup: applied=%v err=%v", applied, err)
	}
	f.events = nil
	return f
}

func (f *homeFeedFixture) post(t *testing.T, body string) HomeFeedCopy {
	t.Helper()
	if _, err := f.source.store.PostToFeed(f.owner, f.feed.ID, []byte(body)); err != nil {
		t.Fatal(err)
	}
	event := f.events[len(f.events)-1]
	return *event.Feed
}

func feedBodies(t *testing.T, store *Store, id string) []string {
	t.Helper()
	posts, _, err := store.FeedPosts(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	bodies := make([]string, len(posts))
	for i := range posts {
		bodies[i] = posts[i].Ciphertext
	}
	return bodies
}

func TestHomeFeedCopyRetentionConverges(t *testing.T) {
	t.Run("max posts rollover", func(t *testing.T) {
		f := newHomeFeedFixture(t, FeedOptions{MaxPostsPerFeed: 2})
		for _, body := range []string{"one", "two", "three"} {
			if applied, err := f.target.store.ApplyHomeFeedCopy(f.post(t, body)); err != nil || !applied {
				t.Fatalf("apply %q: applied=%v err=%v", body, applied, err)
			}
		}
		if got := feedBodies(t, f.target.store, f.feed.ID); !reflect.DeepEqual(got, []string{"two", "three"}) {
			t.Fatalf("retained bodies = %v", got)
		}
	})

	t.Run("max bytes rollover", func(t *testing.T) {
		f := newHomeFeedFixture(t, FeedOptions{MaxBytesPerFeed: 6})
		for _, body := range []string{"aaa", "bbb", "ccc"} {
			if applied, err := f.target.store.ApplyHomeFeedCopy(f.post(t, body)); err != nil || !applied {
				t.Fatalf("apply %q: applied=%v err=%v", body, applied, err)
			}
		}
		if got := feedBodies(t, f.target.store, f.feed.ID); !reflect.DeepEqual(got, []string{"bbb", "ccc"}) {
			t.Fatalf("retained bodies = %v", got)
		}
	})

	t.Run("out of order old copy is applied then trimmed", func(t *testing.T) {
		f := newHomeFeedFixture(t, FeedOptions{MaxPostsPerFeed: 2})
		copies := []HomeFeedCopy{f.post(t, "one"), f.post(t, "two"), f.post(t, "three")}
		for _, index := range []int{1, 2, 0} {
			if applied, err := f.target.store.ApplyHomeFeedCopy(copies[index]); err != nil || !applied {
				t.Fatalf("apply index %d: applied=%v err=%v", index, applied, err)
			}
		}
		if got := feedBodies(t, f.target.store, f.feed.ID); !reflect.DeepEqual(got, []string{"two", "three"}) {
			t.Fatalf("retained bodies = %v", got)
		}
	})

	t.Run("reconnect catch-up replaces older retained post", func(t *testing.T) {
		f := newHomeFeedFixture(t, FeedOptions{MaxPostsPerFeed: 2})
		first := f.post(t, "one")
		second := f.post(t, "two")
		for _, copy := range []HomeFeedCopy{first, second} {
			if _, err := f.target.store.ApplyHomeFeedCopy(copy); err != nil {
				t.Fatal(err)
			}
		}
		f.post(t, "three")
		if err := f.source.store.ForEachHomeFeedCopy(f.owner, func(copy HomeFeedCopy) error {
			_, applyErr := f.target.store.ApplyHomeFeedCopy(copy)
			return applyErr
		}); err != nil {
			t.Fatal(err)
		}
		if got := feedBodies(t, f.target.store, f.feed.ID); !reflect.DeepEqual(got, []string{"two", "three"}) {
			t.Fatalf("retained bodies = %v", got)
		}
	})

	t.Run("smaller home keeps fewer newest posts", func(t *testing.T) {
		owner := testOwner(t)
		source := feedHarness(t, FeedOptions{MaxPostsPerFeed: 3})
		target := feedHarness(t, FeedOptions{MaxPostsPerFeed: 2})
		var events []HomeEvent
		source.store.SetHomeHook(func(event HomeEvent) { events = append(events, event) })
		feed, err := source.store.CreateFeed(owner, FeedCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if applied, err := target.store.ApplyHomeSetup(*events[0].Setup); err != nil || !applied {
			t.Fatalf("apply larger-retention setup: applied=%v err=%v", applied, err)
		}
		for _, body := range []string{"one", "two", "three"} {
			if _, err := source.store.PostToFeed(owner, feed.ID, []byte(body)); err != nil {
				t.Fatal(err)
			}
			if applied, err := target.store.ApplyHomeFeedCopy(*events[len(events)-1].Feed); err != nil || !applied {
				t.Fatalf("apply %q: applied=%v err=%v", body, applied, err)
			}
		}
		if got := feedBodies(t, target.store, feed.ID); !reflect.DeepEqual(got, []string{"two", "three"}) {
			t.Fatalf("smaller home retained = %v", got)
		}
	})
}
