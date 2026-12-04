package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// The owner's post routes. A post is opaque ciphertext text: the node checks
// its size and UTF-8 and stores it as sent.

func (s *Server) handleFeedPost(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		ID         string `json:"id"`
		Ciphertext string `json:"ciphertext"`
	}
	if !decodeFeedJSON(w, r, &req, maxFeedPostBody) {
		return
	}
	post, err := store.PostToFeed(owner, req.ID, []byte(req.Ciphertext))
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	feedPostsStored.Inc()
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "post": map[string]any{"id": post.ID, "time": post.Time}})
}

func (s *Server) handleFeedPosts(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		ID    string `json:"id"`
		Since int64  `json:"since"`
		After string `json:"after"`
	}
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	from, ok := feedStartSeq(req.Since, req.After)
	if !ok {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "since or after is invalid.")
		return
	}
	posts, more, err := store.OwnerFeedPosts(owner, req.ID, from)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, feedPostsAnswer(posts, more))
}

func (s *Server) handleFeedUnpost(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		ID     string `json:"id"`
		PostID string `json:"post_id"`
	}
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	if err := store.DeleteFeedPost(owner, req.ID, req.PostID); err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "deleted": true})
}

// feedStartSeq is the first post sequence a since time and an after cursor
// allow: the later of the two.
func feedStartSeq(since int64, after string) (uint64, bool) {
	from := capbox.SeqSince(since)
	if since < 0 {
		return 0, false
	}
	if after != "" {
		seq, ok := capbox.SeqAfter(after)
		if !ok {
			return 0, false
		}
		if seq > from {
			from = seq
		}
	}
	return from, true
}

// feedPostsAnswer is a page of posts. It carries the posts and the cursor
// only; nothing about members.
func feedPostsAnswer(posts []capbox.FeedPost, more bool) map[string]any {
	if posts == nil {
		posts = []capbox.FeedPost{}
	}
	out := map[string]any{"status": "success", "posts": posts, "more": more}
	if len(posts) > 0 {
		out["next"] = posts[len(posts)-1].ID
	}
	return out
}
