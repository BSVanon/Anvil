package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakFeedOwner(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		clock := &logLeakReadClock{now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
		rig := &feedRig{newQueueRig(t, capbox.Options{Now: clock.read}, nil)}
		rig.store.SetFeeds(capbox.FeedOptions{})
		_, owner, signer := newKeyWallet(t)
		c.s.Address = owner
		path := "/feeds/" + operation
		if !success {
			return c.feedOwnerRefusal(rig, signer, operation, path)
		}
		count, answer, fields := c.feedOwnerSuccess(rig, owner, signer, operation, path, clock)
		c.accept(answer, fields)
		return count
	})
}

func (c *logLeakBoxCall) feedOwnerRefusal(rig *feedRig, signer wallet.Interface, operation, path string) int {
	c.t.Helper()
	c.s.Path = c.s.TxID[:32]
	payload := logLeakBoxJSON{"id": c.s.Path}
	contract := logLeakCodedError(404, "ERR_FEED_NOT_FOUND", "No feed or member with that ID belongs to this identity.")
	switch operation {
	case "create":
		const invalidBytes = 17_412_563
		c.s.Form = strconv.Itoa(invalidBytes)
		payload = logLeakBoxJSON{"max_bytes": invalidBytes}
		contract = logLeakCodedError(400, "ERR_INVALID_FEED_OPTION", "A feed option is invalid or out of range.")
	case "list":
		payload = logLeakBoxJSON{"unexpected": c.s.Body}
		contract = logLeakCodedError(400, "ERR_INVALID_FEED_REQUEST", "The request body is not a valid feed request.")
	case "post":
		payload["ciphertext"] = c.s.Body
	case "posts":
		payload["after"] = c.s.TxID[32:48]
		c.s.Form = c.s.TxID[32:48]
	case "unpost":
		c.s.Form = c.s.TxID[32:48]
		payload["post_id"] = c.s.Form
	case "revoke", "rotate":
		c.s.Form = c.s.TxID[32:48]
		payload["member_id"] = c.s.Form
	}
	c.refuse(c.ownerRequest(rig.queueRig, signer, path, payload), contract, nil)
	return 0
}

func (c *logLeakBoxCall) feedOwnerSuccess(rig *feedRig, owner string, signer wallet.Interface, operation, path string, clock *logLeakReadClock) (int, queueAnswer, logLeakBoxJSON) {
	t := c.t
	store := rig.store
	post := func(payload logLeakBoxJSON) queueAnswer { return c.ownerRequest(rig.queueRig, signer, path, payload) }
	want := logLeakBoxJSON{"status": "success"}
	now := rig.clock.Now().Unix()
	if operation == "create" {
		const maxBytes = 7_412_563
		c.s.Form = strconv.Itoa(maxBytes)
		events := countLogLeakHomeEvents(store, owner)
		answer := post(logLeakBoxJSON{"max_bytes": maxBytes})
		feeds, err := store.ListFeeds(owner)
		require.NoError(t, err)
		require.Len(t, feeds, 1)
		want["feed"] = capbox.FeedView{ID: feeds[0].ID, Kind: capbox.KindFeed, CreatedAt: now,
			MaxAgeSeconds: capbox.DefaultMaxPostAgeSeconds, MaxPosts: capbox.DefaultMaxPostsPerFeed, MaxBytes: maxBytes}
		return len(*events), answer, want
	}

	feed, err := store.CreateFeed(owner, capbox.FeedCreateOptions{})
	require.NoError(t, err)
	c.s.Path = feed.ID
	id := logLeakBoxJSON{"id": feed.ID}
	switch operation {
	case "list":
		_, other, _ := newKeyWallet(t)
		decoy, err := store.CreateFeed(other, capbox.FeedCreateOptions{})
		require.NoError(t, err)
		clock.arm((*capbox.Store).ListFeeds)
		var fresh capbox.FeedView
		c.freshWrite = func(string) {
			var err error
			fresh, err = store.CreateFeed(owner, capbox.FeedCreateOptions{})
			require.NoError(t, err)
			c.s.RegisterExact("fresh feed ID", fresh.ID)
			c.s.RegisterExact("fresh feed created_at", strconv.FormatInt(fresh.CreatedAt, 10))
		}
		answer := post(logLeakBoxJSON{})
		require.NotContains(t, string(answer.body), decoy.ID)
		feeds := []capbox.FeedView{feed, fresh}
		slices.SortFunc(feeds, func(a, b capbox.FeedView) int { return strings.Compare(a.ID, b.ID) })
		want["feeds"] = feeds
		return clock.witness(t, 2), answer, want
	case "delete":
		events := countLogLeakHomeEvents(store, owner)
		answer := post(id)
		live, err := store.ListFeeds(owner)
		require.NoError(t, err)
		require.Empty(t, live)
		want["deleted"] = true
		return len(*events), answer, want
	case "issue":
		events := countLogLeakHomeEvents(store, owner)
		answer := post(id)
		members, err := store.ListMembers(owner, feed.ID)
		require.NoError(t, err)
		require.Len(t, members, 1)
		secret := logLeakBoxResponseField(t, answer, "secret")
		require.NoError(t, store.FeedAuthorize(feed.ID, secret))
		c.s.Form = secret
		want["secret"], want["member_id"] = secret, members[0].ID
		return len(*events), answer, want
	case "members", "revoke", "rotate":
		return c.feedMemberSuccess(rig, owner, feed.ID, operation, post, clock)
	case "post", "posts", "unpost":
		return c.feedPostSuccess(rig, owner, feed.ID, operation, post, clock)
	default:
		t.Fatalf("unknown feed operation %q", operation)
		return 0, queueAnswer{}, nil
	}
}

func (c *logLeakBoxCall) feedMemberSuccess(rig *feedRig, owner, feed, operation string, post func(logLeakBoxJSON) queueAnswer, clock *logLeakReadClock) (int, queueAnswer, logLeakBoxJSON) {
	t := c.t
	store := rig.store
	member, oldSecret, err := store.IssueMember(owner, feed)
	require.NoError(t, err)
	c.s.Form, c.s.Body = member, oldSecret
	want := logLeakBoxJSON{"status": "success"}
	if operation == "members" {
		decoyFeed, err := store.CreateFeed(owner, capbox.FeedCreateOptions{})
		require.NoError(t, err)
		decoy, _, err := store.IssueMember(owner, decoyFeed.ID)
		require.NoError(t, err)
		clock.arm((*capbox.Store).ListMembers)
		members := []capbox.MemberView{{ID: member, CreatedAt: rig.clock.Now().Unix()}}
		c.freshWrite = func(string) {
			fresh, secret, err := store.IssueMember(owner, feed)
			require.NoError(t, err)
			createdAt := rig.clock.Now().Unix()
			c.s.RegisterExact("fresh member ID", fresh)
			c.s.RegisterExact("fresh member secret", secret)
			c.s.RegisterExact("fresh member created_at", strconv.FormatInt(createdAt, 10))
			members = append(members, capbox.MemberView{ID: fresh, CreatedAt: createdAt})
		}
		answer := post(logLeakBoxJSON{"id": feed})
		require.NotContains(t, string(answer.body), decoy)
		slices.SortFunc(members, func(a, b capbox.MemberView) int { return strings.Compare(a.ID, b.ID) })
		want["members"] = members
		return clock.witness(t, 2), answer, want
	}
	events := countLogLeakHomeEvents(store, owner)
	answer := post(logLeakBoxJSON{"id": feed, "member_id": member})
	if operation == "revoke" {
		require.Error(t, store.FeedAuthorize(feed, oldSecret))
		want["revoked"] = true
	} else {
		secret := logLeakBoxResponseField(t, answer, "secret")
		require.NotEqual(t, oldSecret, secret)
		require.NoError(t, store.FeedAuthorize(feed, secret))
		c.s.Panic = secret
		want["secret"] = secret
		want["previous_secret_valid_until"] = rig.clock.Now().Add(capbox.DefaultRotationGrace).Unix()
	}
	return len(*events), answer, want
}

func logLeakFeedPage(post capbox.FeedPost) logLeakBoxJSON {
	return logLeakBoxJSON{"status": "success", "posts": []capbox.FeedPost{post}, "more": false, "next": post.ID}
}

func (c *logLeakBoxCall) feedPostSuccess(rig *feedRig, owner, feed, operation string, post func(logLeakBoxJSON) queueAnswer, clock *logLeakReadClock) (int, queueAnswer, logLeakBoxJSON) {
	t := c.t
	store := rig.store
	if operation == "post" {
		events := countLogLeakHomeEvents(store, owner)
		answer := post(logLeakBoxJSON{"id": feed, "ciphertext": c.s.Body})
		posts, more, err := store.OwnerFeedPosts(owner, feed, 0)
		require.NoError(t, err)
		require.False(t, more)
		require.Len(t, posts, 1)
		require.Equal(t, c.s.Body, posts[0].Ciphertext)
		return len(*events), answer, logLeakBoxJSON{"status": "success",
			"post": logLeakBoxJSON{"id": posts[0].ID, "time": rig.clock.Now().Unix()}}
	}
	entry, err := store.PostToFeed(owner, feed, []byte(c.s.Body))
	require.NoError(t, err)
	if operation == "posts" {
		latest, err := store.PostToFeed(owner, feed, []byte(c.s.Body+"-next"))
		require.NoError(t, err)
		c.s.Form = entry.ID
		const since = 1_723_456_789
		c.s.Panic = strconv.Itoa(since)
		decoyFeed, err := store.CreateFeed(owner, capbox.FeedCreateOptions{})
		require.NoError(t, err)
		// Advance the store clock so the decoy falls beyond the request cursor.
		clock.now = func() time.Time { return rig.clock.Now().Add(time.Second) }
		const decoyBody = "out-of-scope-feed-post"
		_, err = store.PostToFeed(owner, decoyFeed.ID, []byte(decoyBody))
		require.NoError(t, err)
		clock.arm((*capbox.Store).OwnerFeedPosts)
		var fresh capbox.FeedPost
		c.freshWrite = func(value string) {
			var err error
			fresh, err = store.PostToFeed(owner, feed, []byte(value))
			require.NoError(t, err)
			c.s.RegisterExact("fresh post ciphertext", fresh.Ciphertext)
			c.s.RegisterExact("fresh post ID", fresh.ID)
			c.s.RegisterExact("fresh post time", strconv.FormatInt(fresh.Time, 10))
		}
		answer := post(logLeakBoxJSON{"id": feed, "after": entry.ID, "since": since})
		require.NotContains(t, string(answer.body), decoyBody)
		page := logLeakFeedPage(fresh)
		page["posts"] = []capbox.FeedPost{latest, fresh}
		return clock.witness(t, 3), answer, page
	}
	c.s.Form = entry.ID
	events := countLogLeakHomeEvents(store, owner)
	answer := post(logLeakBoxJSON{"id": feed, "post_id": entry.ID})
	posts, _, err := store.OwnerFeedPosts(owner, feed, 0)
	require.NoError(t, err)
	require.Empty(t, posts)
	return len(*events), answer, logLeakBoxJSON{"status": "success", "deleted": true}
}

func logLeakFeedRead() logLeakCountedProbe {
	return logLeakBoxProbe(true, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		rig := newFeedRig(t, capbox.FeedOptions{})
		_, owner, _ := newKeyWallet(t)
		feed, err := rig.store.CreateFeed(owner, capbox.FeedCreateOptions{})
		require.NoError(t, err)
		_, secret, err := rig.store.IssueMember(owner, feed.ID)
		require.NoError(t, err)
		entry, err := rig.store.PostToFeed(owner, feed.ID, []byte(c.s.Body))
		require.NoError(t, err)
		c.s.Path = feed.ID
		c.s.Form = secret
		capability := secret
		if !success {
			capability = c.s.Upstream
		}
		before := logLeakBoxCounter(feedReadsServed.Name())
		answer := c.request(rig.srv, nil, http.MethodGet, "/f/"+feed.ID, "", http.Header{
			queueSecretHeader: {capability},
		})
		if success {
			c.accept(answer, logLeakFeedPage(entry))
		} else {
			c.refuse(answer, logLeakJSONContract(404, feedRefusedBody), nil)
		}
		require.Equal(t, "no-store", answer.header.Get("Cache-Control"))
		return int(logLeakBoxCounter(feedReadsServed.Name()) - before)
	})
}
