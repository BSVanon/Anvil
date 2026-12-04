package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func decodeFeedPage(t *testing.T, a queueAnswer) (posts []map[string]any, raw map[string]any) {
	t.Helper()
	if a.code != http.StatusOK {
		t.Fatalf("read = %d %s", a.code, a.body)
	}
	if err := json.Unmarshal(a.body, &raw); err != nil {
		t.Fatal(err)
	}
	list, _ := raw["posts"].([]any)
	for _, p := range list {
		posts = append(posts, p.(map[string]any))
	}
	return posts, raw
}

func TestFeedReaderSeesPostsSinceATime(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	t0 := f.clock.Now().Unix()
	f.post(t, owner, id, "early-ciphertext")
	f.clock.Advance(100 * time.Second)
	f.post(t, owner, id, "late-ciphertext")

	posts, _ := decodeFeedPage(t, f.read(t, id, secret, ""))
	if len(posts) != 2 || posts[0]["ciphertext"] != "early-ciphertext" || posts[1]["ciphertext"] != "late-ciphertext" {
		t.Fatalf("all = %v", posts)
	}
	if int64(posts[0]["time"].(float64)) != t0 {
		t.Fatalf("time = %v, want %d", posts[0]["time"], t0)
	}
	since := f.clock.Now().Unix() - 50
	posts, _ = decodeFeedPage(t, f.read(t, id, secret, "since="+itoa(since)))
	if len(posts) != 1 || posts[0]["ciphertext"] != "late-ciphertext" {
		t.Fatalf("since = %v", posts)
	}
	posts, _ = decodeFeedPage(t, f.read(t, id, secret, "since="+itoa(f.clock.Now().Unix()+1)))
	if len(posts) != 0 {
		t.Fatalf("since the future = %v", posts)
	}
	// The cursor continues exactly where a page ended.
	first, _ := decodeFeedPage(t, f.read(t, id, secret, ""))
	posts, _ = decodeFeedPage(t, f.read(t, id, secret, "after="+first[0]["id"].(string)))
	if len(posts) != 1 || posts[0]["ciphertext"] != "late-ciphertext" {
		t.Fatalf("after = %v", posts)
	}
	for _, q := range []string{"since=-1", "since=x", "after=nope"} {
		f.read(t, id, secret, q).codeIs(t, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST")
	}
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestFeedResponsesCarryNoMemberInformation(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, ownerHex, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	memA, secA := f.issue(t, owner, id)
	memB, secB := f.issue(t, owner, id)
	f.post(t, owner, id, "payload")

	a, b := f.read(t, id, secA, ""), f.read(t, id, secB, "")
	if a.code != http.StatusOK || !bytes.Equal(a.body, b.body) {
		t.Fatalf("two members got different answers:\n%s\n%s", a.body, b.body)
	}
	_, raw := decodeFeedPage(t, a)
	for key := range raw {
		if key != "status" && key != "posts" && key != "more" && key != "next" {
			t.Fatalf("answer has an extra field %q: %s", key, a.body)
		}
	}
	posts, _ := decodeFeedPage(t, a)
	for key := range posts[0] {
		if key != "id" && key != "time" && key != "ciphertext" {
			t.Fatalf("post has an extra field %q", key)
		}
	}
	for _, marker := range []string{memA, memB, secA, secB, ownerHex} {
		if bytes.Contains(a.body, []byte(marker)) {
			t.Fatalf("answer carries %q", marker)
		}
	}
	for k, v := range a.header {
		joined := strings.Join(v, ",")
		for _, marker := range []string{memA, memB, secA, secB, ownerHex} {
			if strings.Contains(joined, marker) {
				t.Fatalf("header %s carries member or owner data", k)
			}
		}
	}
}

func TestFeedOnlyTheOwnerPostsOverBRC31(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	_, _, stranger := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)

	// Another authenticated identity cannot post, list, issue or delete.
	for path, body := range map[string]map[string]any{
		"/feeds/post":    {"id": id, "ciphertext": "x"},
		"/feeds/issue":   {"id": id},
		"/feeds/posts":   {"id": id},
		"/feeds/members": {"id": id},
		"/feeds/delete":  {"id": id},
		"/feeds/unpost":  {"id": id, "post_id": "0000000000000001"},
	} {
		out, code := authPost(t, stranger, f.ts.URL+path, body)
		if code != http.StatusNotFound || out["code"] != "ERR_FEED_NOT_FOUND" {
			t.Fatalf("stranger %s = %d %v", path, code, out)
		}
	}
	// No login at all.
	for _, path := range []string{"/feeds/post", "/feeds/create", "/feeds/list"} {
		resp, err := http.Post(f.ts.URL+path, "application/json", strings.NewReader(`{"id":"`+id+`","ciphertext":"anon"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous %s = %d", path, resp.StatusCode)
		}
	}
	// The operator token is not an owner credential.
	req, _ := http.NewRequest(http.MethodPost, f.ts.URL+"/feeds/post", strings.NewReader(`{"id":"`+id+`","ciphertext":"op"}`))
	req.Header.Set("X-Anvil-Auth", "test-operator-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("the operator token posted to a feed")
	}
	// A member's secret reads; it does not post, over any verb or header.
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		req, _ := http.NewRequest(method, f.ts.URL+"/f/"+id, strings.NewReader("member-post"))
		req.Header.Set(queueSecretHeader, secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("%s /f/{id} = %d", method, resp.StatusCode)
		}
	}
	posts, _ := decodeFeedPage(t, f.read(t, id, secret, ""))
	if len(posts) != 0 {
		t.Fatalf("a non-owner post landed: %v", posts)
	}
	f.post(t, owner, id, "owner-post")
	posts, _ = decodeFeedPage(t, f.read(t, id, secret, ""))
	if len(posts) != 1 || posts[0]["ciphertext"] != "owner-post" {
		t.Fatalf("owner post = %v", posts)
	}
}

func TestFeedRevokedSecretIsRefusedAtOnce(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	memA, secA := f.issue(t, owner, id)
	_, secB := f.issue(t, owner, id)
	f.post(t, owner, id, "p")
	if a := f.read(t, id, secA, ""); a.code != http.StatusOK {
		t.Fatal(a.code)
	}
	out, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": memA})
	if code != http.StatusOK || out["revoked"] != true {
		t.Fatalf("revoke = %d %v", code, out)
	}
	if a := f.read(t, id, secA, ""); string(a.body) != feedRefusedBody || a.code != http.StatusNotFound {
		t.Fatalf("revoked read = %d %s", a.code, a.body)
	}
	if a := f.read(t, id, secB, ""); a.code != http.StatusOK {
		t.Fatalf("the other member after a revoke = %d %s", a.code, a.body)
	}
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": memA}); code != http.StatusNotFound {
		t.Fatalf("second revoke = %d", code)
	}
}

func TestFeedRotatedSecretWorksThroughTheGraceThenIsRefused(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	mem, old := f.issue(t, owner, id)
	out, code := authPost(t, owner, f.ts.URL+"/feeds/rotate", map[string]any{"id": id, "member_id": mem})
	fresh, _ := out["secret"].(string)
	until, _ := out["previous_secret_valid_until"].(float64)
	if code != http.StatusOK || fresh == "" || fresh == old || int64(until) != f.clock.Now().Unix()+int64(capbox.DefaultRotationGrace.Seconds()) {
		t.Fatalf("rotate = %d %v", code, out)
	}
	f.clock.Advance(capbox.DefaultRotationGrace - time.Second)
	if a := f.read(t, id, old, ""); a.code != http.StatusOK {
		t.Fatalf("old secret inside the grace = %d %s", a.code, a.body)
	}
	f.clock.Advance(time.Second)
	if a := f.read(t, id, old, ""); string(a.body) != feedRefusedBody {
		t.Fatalf("old secret after the grace = %d %s", a.code, a.body)
	}
	if a := f.read(t, id, fresh, ""); a.code != http.StatusOK {
		t.Fatalf("new secret = %d %s", a.code, a.body)
	}
}

func TestFeedRefusalsAreByteIdentical(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	mem, secret := f.issue(t, owner, id)
	rotatedOut, _ := authPost(t, owner, f.ts.URL+"/feeds/rotate", map[string]any{"id": id, "member_id": mem})
	_ = rotatedOut
	f.clock.Advance(capbox.DefaultRotationGrace)
	revMem, revSecret := f.issue(t, owner, id)
	authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": revMem})
	other := f.createFeed(t, owner, nil)

	refusals := map[string]queueAnswer{
		"unknown feed":     f.read(t, strings.Repeat("ab", capbox.IDBytes), secret, ""),
		"malformed id":     f.read(t, "nope", secret, ""),
		"wrong secret":     f.read(t, id, "wrong", ""),
		"no secret":        f.read(t, id, "", ""),
		"expired rotation": f.read(t, id, secret, ""),
		"revoked":          f.read(t, id, revSecret, ""),
		"other feed":       f.read(t, other, secret, ""),
		"secret in query":  f.read(t, id, "", "secret="+secret+"&x-anvil-capability="+secret),
	}
	var want queueAnswer
	for name, a := range refusals {
		if a.code != http.StatusNotFound || string(a.body) != feedRefusedBody {
			t.Fatalf("%s = %d %s", name, a.code, a.body)
		}
		if want.header == nil {
			want = a
			continue
		}
		if a.header.Get("Content-Type") != want.header.Get("Content-Type") ||
			a.header.Get("Access-Control-Allow-Origin") != want.header.Get("Access-Control-Allow-Origin") {
			t.Fatalf("%s headers differ: %v vs %v", name, a.header, want.header)
		}
	}
}

func TestFeedRetentionTrimsThroughTheAPI(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, map[string]any{"max_posts": 2, "max_age_seconds": 60})
	_, secret := f.issue(t, owner, id)
	for _, body := range []string{"one", "two", "three"} {
		f.post(t, owner, id, body)
	}
	posts, _ := decodeFeedPage(t, f.read(t, id, secret, ""))
	if len(posts) != 2 || posts[0]["ciphertext"] != "two" {
		t.Fatalf("count trim = %v", posts)
	}
	f.clock.Advance(61 * time.Second)
	posts, _ = decodeFeedPage(t, f.read(t, id, secret, ""))
	if len(posts) != 0 {
		t.Fatalf("aged posts still served = %v", posts)
	}
	f.post(t, owner, id, "four")
	out, _ := authPost(t, owner, f.ts.URL+"/feeds/list", nil)
	feeds, _ := out["feeds"].([]any)
	if len(feeds) != 1 || feeds[0].(map[string]any)["stored_posts"] != float64(1) {
		t.Fatalf("list after trim = %v", out)
	}
	// Options above the node ceiling are refused.
	out, code := authPost(t, owner, f.ts.URL+"/feeds/create", map[string]any{"max_posts": capbox.DefaultMaxPostsPerFeed + 1})
	if code != http.StatusBadRequest || out["code"] != "ERR_INVALID_FEED_OPTION" {
		t.Fatalf("over the ceiling = %d %v", code, out)
	}
}

func TestFeedOperatorSuspendRefusesReadsAndPosts(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, ownerHex, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	f.post(t, owner, id, "kept")
	for _, target := range []string{`{"box":"` + id + `"}`, `{"owner":"` + ownerHex + `"}`} {
		if a := f.admin(t, http.MethodPost, "/admin/boxes/suspend", target); a.code != http.StatusOK {
			t.Fatalf("suspend %s = %d %s", target, a.code, a.body)
		}
		if a := f.read(t, id, secret, ""); string(a.body) != feedRefusedBody {
			t.Fatalf("suspended read = %d %s", a.code, a.body)
		}
		out, code := authPost(t, owner, f.ts.URL+"/feeds/post", map[string]any{"id": id, "ciphertext": "x"})
		if code != http.StatusForbidden || out["code"] != "ERR_OWNER_SUSPENDED" {
			t.Fatalf("suspended post = %d %v", code, out)
		}
		resume := target
		if a := f.admin(t, http.MethodPost, "/admin/boxes/resume", resume); a.code != http.StatusOK {
			t.Fatalf("resume = %d %s", a.code, a.body)
		}
		posts, _ := decodeFeedPage(t, f.read(t, id, secret, ""))
		if len(posts) != 1 {
			t.Fatalf("stored posts after a suspension = %v", posts)
		}
	}
	list := f.admin(t, http.MethodGet, "/admin/boxes", "")
	if !bytes.Contains(list.body, []byte(`"kind":"feed"`)) || bytes.Contains(list.body, []byte("kept")) || bytes.Contains(list.body, []byte(secret)) {
		t.Fatalf("admin list = %s", list.body)
	}
}

func TestFeedOwnerRoutesListMembersAndDelete(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{MaxFeedsPerOwner: 1, MaxMembersPerFeed: 1})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	mem, secret := f.issue(t, owner, id)
	out, code := authPost(t, owner, f.ts.URL+"/feeds/issue", map[string]any{"id": id})
	if code != http.StatusTooManyRequests || out["code"] != "ERR_FEED_MEMBER_LIMIT" {
		t.Fatalf("member limit = %d %v", code, out)
	}
	out, code = authPost(t, owner, f.ts.URL+"/feeds/create", nil)
	if code != http.StatusTooManyRequests || out["code"] != "ERR_FEED_LIMIT" {
		t.Fatalf("feed limit = %d %v", code, out)
	}
	out, _ = authPost(t, owner, f.ts.URL+"/feeds/members", map[string]any{"id": id})
	raw, _ := json.Marshal(out)
	if !strings.Contains(string(raw), mem) || strings.Contains(string(raw), secret) {
		t.Fatalf("members = %s", raw)
	}
	postID := f.post(t, owner, id, "to-remove")
	out, _ = authPost(t, owner, f.ts.URL+"/feeds/posts", map[string]any{"id": id})
	if posts, _ := out["posts"].([]any); len(posts) != 1 {
		t.Fatalf("owner posts = %v", out)
	}
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/unpost", map[string]any{"id": id, "post_id": postID}); code != http.StatusOK {
		t.Fatalf("unpost = %d", code)
	}
	if posts, _ := decodeFeedPage(t, f.read(t, id, secret, "")); len(posts) != 0 {
		t.Fatalf("post still served after unpost: %v", posts)
	}
	if out, code := authPost(t, owner, f.ts.URL+"/feeds/post", map[string]any{"id": id, "ciphertext": ""}); code != http.StatusBadRequest || out["code"] != "ERR_INVALID_FEED_POST" {
		t.Fatalf("empty post = %d %v", code, out)
	}
	big := strings.Repeat("a", capbox.DefaultMaxPostBytes+1)
	if out, code := authPost(t, owner, f.ts.URL+"/feeds/post", map[string]any{"id": id, "ciphertext": big}); code != http.StatusRequestEntityTooLarge || out["code"] != "ERR_FEED_POST_TOO_LARGE" {
		t.Fatalf("large post = %d %v", code, out)
	}
	if out, code := authPost(t, owner, f.ts.URL+"/feeds/delete", map[string]any{"id": id}); code != http.StatusOK || out["deleted"] != true {
		t.Fatalf("delete = %d %v", code, out)
	}
	if a := f.read(t, id, secret, ""); string(a.body) != feedRefusedBody {
		t.Fatalf("read after delete = %d %s", a.code, a.body)
	}
	// A deleted feed frees the owner's slot.
	f.createFeed(t, owner, nil)
}
