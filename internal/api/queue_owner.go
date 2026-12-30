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

// maxQueueOwnerBody bounds an owner route's JSON body.
const maxQueueOwnerBody = 16 << 10

// The owner routes, behind the same BRC-31 middleware as the messagebox. The
// owner is the authenticated identity; there is no operator-token fallback.
func (s *Server) registerQueueOwnerRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST /queues/create", http.HandlerFunc(s.handleQueueCreate))
	s.registerBRC31Route(sub, "POST /queues/rotate", http.HandlerFunc(s.handleQueueRotate))
	s.registerBRC31Route(sub, "POST /queues/revoke", http.HandlerFunc(s.handleQueueRevoke))
	s.registerBRC31Route(sub, "POST /queues/list", http.HandlerFunc(s.handleQueueList))
	s.registerBRC31Route(sub, "POST /queues/options", http.HandlerFunc(s.handleQueueOptions))
}

func (s *Server) mountQueueOwnerRoutes(wrapped http.Handler) {
	s.mux.Handle("/queues/create", wrapped)
	s.mux.Handle("/queues/rotate", wrapped)
	s.mux.Handle("/queues/revoke", wrapped)
	s.mux.Handle("/queues/list", wrapped)
	s.mux.Handle("/queues/options", wrapped)
}

// queueOwner returns the store and the authenticated owner, or writes the
// refusal.
func (s *Server) queueOwner(w http.ResponseWriter, r *http.Request) (*capbox.Store, string, bool) {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return nil, "", false
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return nil, "", false
	}
	return store, hex.EncodeToString(identity.Compressed()), true
}

// decodeQueueOwnerJSON reads a small JSON object. An empty body is an empty
// object.
func decodeQueueOwnerJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxQueueOwnerBody+1))
	if err != nil || len(raw) > maxQueueOwnerBody {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_QUEUE_OPTION", "The request body could not be read.")
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_QUEUE_OPTION", "The request body is not a valid queue request.")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_QUEUE_OPTION", "The request body is not a valid queue request.")
		return false
	}
	return true
}

func (s *Server) handleQueueCreate(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	// The messagebox member rule: where the node requires a sender
	// certificate, only an admitted identity may create a queue.
	if !s.senderCertificateAllowed(r.Context(), owner) {
		writeCodedError(w, http.StatusForbidden, "ERR_SENDER_CERTIFICATE_REQUIRED", "A valid sender certificate is required.")
		return
	}
	// The owner must be homed here: a queue's messages land in this node's
	// messagebox and are never forwarded.
	if res, err := s.homeResolverOrDefault().Resolve(owner); err == nil && res.State == messaging.Elsewhere {
		writeCodedError(w, http.StatusConflict, "ERR_OWNER_NOT_HOMED", "The owner's messagebox is homed on another node.")
		return
	}
	var opts capbox.QueueOptions
	if !decodeQueueOwnerJSON(w, r, &opts) {
		return
	}
	view, secret, err := store.Create(owner, opts)
	if err != nil {
		s.writeQueueOwnerError(w, err)
		return
	}
	answer := map[string]any{"status": "success", "queue": view}
	if secret != "" {
		answer["secret"] = secret
	}
	writeJSON(w, http.StatusOK, answer)
}

type queueIDRequest struct {
	ID string `json:"id"`
}

func (s *Server) handleQueueRotate(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req queueIDRequest
	if !decodeQueueOwnerJSON(w, r, &req) {
		return
	}
	secret, validUntil, err := store.Rotate(owner, req.ID)
	if err != nil {
		s.writeQueueOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "secret": secret, "previous_secret_valid_until": validUntil,
	})
}

func (s *Server) handleQueueRevoke(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req queueIDRequest
	if !decodeQueueOwnerJSON(w, r, &req) {
		return
	}
	if err := store.Revoke(owner, req.ID); err != nil {
		s.writeQueueOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "revoked": true})
}

func (s *Server) handleQueueList(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct{}
	if !decodeQueueOwnerJSON(w, r, &req) {
		return
	}
	queues, err := store.List(owner)
	if err != nil {
		s.writeQueueOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "queues": queues})
}

func (s *Server) handleQueueOptions(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		ID string `json:"id"`
		capbox.QueueOptions
	}
	if !decodeQueueOwnerJSON(w, r, &req) {
		return
	}
	view, err := store.Update(owner, req.ID, req.QueueOptions)
	if err != nil {
		s.writeQueueOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "queue": view})
}

func (s *Server) writeQueueOwnerError(w http.ResponseWriter, err error) {
	var rotationLimit *capbox.RotationLimitError
	switch {
	case errors.Is(err, capbox.ErrNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUE_NOT_FOUND", "No live queue with that ID belongs to this identity.")
	case errors.Is(err, capbox.ErrBoxLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_QUEUE_LIMIT", "This identity has reached its queue limit.")
	case errors.As(err, &rotationLimit):
		seconds := int64(rotationLimit.RetryAfter / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_QUEUE_ROTATION_LIMIT",
			fmt.Sprintf("Too many secrets are still within their promised grace; retry in %d seconds.", seconds))
	case errors.Is(err, capbox.ErrSecureFirstUsePay):
		writeCodedError(w, http.StatusBadRequest, "ERR_SECURE_FIRST_USE_PAID", "Secure-on-first-use is refused on paid queues.")
	case errors.Is(err, capbox.ErrTollScriptInvalid):
		writeCodedError(w, http.StatusBadRequest, "ERR_TOLL_SCRIPT_INVALID", "A toll pool item is not a BRC-29 key ID, or repeats another item.")
	case errors.Is(err, capbox.ErrInvalidOption), errors.Is(err, capbox.ErrInvalidOwner):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_QUEUE_OPTION", "A queue option is invalid or out of range.")
	case errors.Is(err, capbox.ErrOwnerSuspended):
		writeCodedError(w, http.StatusForbidden, "ERR_OWNER_SUSPENDED", "The node operator has suspended this identity's queues.")
	default:
		s.logger.Error("queue owner request failed", "error_class", errclass.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The queue request could not be completed.")
	}
}
