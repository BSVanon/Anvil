package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

const (
	// maxFeedOwnerBody bounds the owner routes' JSON bodies other than a post.
	maxFeedOwnerBody = 16 << 10
	// maxFeedPostBody bounds a post request at the worst-case JSON escape
	// expansion of the largest post a node may allow.
	maxFeedPostBody = 6*capbox.MaxPostBytesCeiling + (16 << 10)
)

// The owner routes, behind the same BRC-31 middleware as the queue owner
// routes. The owner is the authenticated identity; there is no operator-token
// fallback, so only the owner posts.
func (s *Server) registerFeedOwnerRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST /feeds/create", http.HandlerFunc(s.handleFeedCreate))
	s.registerBRC31Route(sub, "POST /feeds/list", http.HandlerFunc(s.handleFeedList))
	s.registerBRC31Route(sub, "POST /feeds/delete", http.HandlerFunc(s.handleFeedDelete))
	s.registerBRC31Route(sub, "POST /feeds/issue", http.HandlerFunc(s.handleFeedIssue))
	s.registerBRC31Route(sub, "POST /feeds/revoke", http.HandlerFunc(s.handleFeedRevoke))
	s.registerBRC31Route(sub, "POST /feeds/rotate", http.HandlerFunc(s.handleFeedRotate))
	s.registerBRC31Route(sub, "POST /feeds/members", http.HandlerFunc(s.handleFeedMembers))
	s.registerBRC31Route(sub, "POST /feeds/post", http.HandlerFunc(s.handleFeedPost))
	s.registerBRC31Route(sub, "POST /feeds/posts", http.HandlerFunc(s.handleFeedPosts))
	s.registerBRC31Route(sub, "POST /feeds/unpost", http.HandlerFunc(s.handleFeedUnpost))
}

func (s *Server) mountFeedOwnerRoutes(wrapped http.Handler) {
	s.mux.Handle("/feeds/create", wrapped)
	s.mux.Handle("/feeds/list", wrapped)
	s.mux.Handle("/feeds/delete", wrapped)
	s.mux.Handle("/feeds/issue", wrapped)
	s.mux.Handle("/feeds/revoke", wrapped)
	s.mux.Handle("/feeds/rotate", wrapped)
	s.mux.Handle("/feeds/members", wrapped)
	s.mux.Handle("/feeds/post", wrapped)
	s.mux.Handle("/feeds/posts", wrapped)
	s.mux.Handle("/feeds/unpost", wrapped)
}

// feedOwner returns the store and the authenticated owner, or writes the
// refusal.
func (s *Server) feedOwner(w http.ResponseWriter, r *http.Request) (*capbox.Store, string, bool) {
	store := s.feedStore()
	if store == nil {
		writeFeedsDisabled(w)
		return nil, "", false
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return nil, "", false
	}
	return store, hex.EncodeToString(identity.Compressed()), true
}

// decodeFeedJSON reads a small JSON object of at most limit bytes. An empty
// body is an empty object.
func decodeFeedJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "The request body could not be read.")
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "The request body is not a valid feed request.")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "The request body is not a valid feed request.")
		return false
	}
	return true
}

type feedIDRequest struct {
	ID string `json:"id"`
}

type feedMemberRequest struct {
	ID       string `json:"id"`
	MemberID string `json:"member_id"`
}

func (s *Server) handleFeedCreate(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	// The messagebox member rule: where the node requires a sender
	// certificate, only an admitted identity may create a feed.
	if !s.senderCertificateAllowed(r.Context(), owner) {
		writeCodedError(w, http.StatusForbidden, "ERR_SENDER_CERTIFICATE_REQUIRED", "A valid sender certificate is required.")
		return
	}
	// The owner must be homed here, as for a queue: a feed is a service of
	// the node that serves the owner's messagebox.
	if res, err := s.homeResolverOrDefault().Resolve(owner); err == nil && res.State == messaging.Elsewhere {
		writeCodedError(w, http.StatusConflict, "ERR_OWNER_NOT_HOMED", "The owner's messagebox is homed on another node.")
		return
	}
	var opts capbox.FeedCreateOptions
	if !decodeFeedJSON(w, r, &opts, maxFeedOwnerBody) {
		return
	}
	view, err := store.CreateFeed(owner, opts)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "feed": view})
}

func (s *Server) handleFeedList(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req struct{}
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	feeds, err := store.ListFeeds(owner)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "feeds": feeds})
}

func (s *Server) handleFeedDelete(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req feedIDRequest
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	if err := store.DeleteFeed(owner, req.ID); err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "deleted": true})
}

func (s *Server) handleFeedIssue(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req feedIDRequest
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	memberID, secret, err := store.IssueMember(owner, req.ID)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "member_id": memberID, "secret": secret})
}

func (s *Server) handleFeedRevoke(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req feedMemberRequest
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	if err := store.RevokeMember(owner, req.ID, req.MemberID); err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "revoked": true})
}

func (s *Server) handleFeedRotate(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req feedMemberRequest
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	secret, validUntil, err := store.RotateMember(owner, req.ID, req.MemberID)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "secret": secret, "previous_secret_valid_until": validUntil,
	})
}

func (s *Server) handleFeedMembers(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.feedOwner(w, r)
	if !ok {
		return
	}
	var req feedIDRequest
	if !decodeFeedJSON(w, r, &req, maxFeedOwnerBody) {
		return
	}
	members, err := store.ListMembers(owner, req.ID)
	if err != nil {
		s.writeFeedOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "members": members})
}

func (s *Server) writeFeedOwnerError(w http.ResponseWriter, err error) {
	var rotationLimit *capbox.RotationLimitError
	switch {
	case errors.Is(err, capbox.ErrFeedsDisabled):
		writeFeedsDisabled(w)
	case errors.Is(err, capbox.ErrNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_FEED_NOT_FOUND", "No feed or member with that ID belongs to this identity.")
	case errors.Is(err, capbox.ErrFeedLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_FEED_LIMIT", "This identity has reached its feed limit.")
	case errors.Is(err, capbox.ErrMemberLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_FEED_MEMBER_LIMIT", "This feed has reached its member limit.")
	case errors.Is(err, capbox.ErrFeedStoreFull):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_FEED_STORE_FULL", "Node feed store is full.")
	case errors.As(err, &rotationLimit):
		seconds := int64(rotationLimit.RetryAfter / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_FEED_ROTATION_LIMIT",
			fmt.Sprintf("Too many secrets are still within their promised grace; retry in %d seconds.", seconds))
	case errors.Is(err, capbox.ErrInvalidOption), errors.Is(err, capbox.ErrInvalidOwner):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_OPTION", "A feed option is invalid or out of range.")
	case errors.Is(err, capbox.ErrBodyTooLarge):
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_FEED_POST_TOO_LARGE", "The post exceeds this feed's size limit.")
	case errors.Is(err, capbox.ErrBodyInvalid):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_POST", "The post must be non-empty UTF-8 text.")
	case errors.Is(err, capbox.ErrOwnerSuspended), errors.Is(err, capbox.ErrFeedSuspended):
		writeCodedError(w, http.StatusForbidden, "ERR_OWNER_SUSPENDED", "The node operator has suspended this feed or identity.")
	default:
		// The error only: never the feed, secret, post or client address.
		s.logger.Error("feed owner request failed", "error_class", errclass.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The feed request could not be completed.")
	}
}
