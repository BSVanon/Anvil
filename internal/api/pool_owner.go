package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/errclass"
)

// maxPoolOwnerBody bounds an owner route's JSON body. A publish batch fits
// in it; an owner publishes a larger set in several batches.
const maxPoolOwnerBody = 4 << 20

// maxPoolSmallBody bounds the owner routes that carry only IDs: create, list,
// remove and delete.
const maxPoolSmallBody = 4 << 10

// The owner routes, behind the same BRC-31 middleware as the queue owner
// routes. The owner is the authenticated identity; there is no operator-token
// fallback.
func (s *Server) registerPoolOwnerRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST /pools/create", http.HandlerFunc(s.handlePoolCreate))
	s.registerBRC31Route(sub, "POST /pools/publish", http.HandlerFunc(s.handlePoolPublish))
	s.registerBRC31Route(sub, "POST /pools/list", http.HandlerFunc(s.handlePoolList))
	s.registerBRC31Route(sub, "POST /pools/remove", http.HandlerFunc(s.handlePoolRemoveItem))
	s.registerBRC31Route(sub, "POST /pools/delete", http.HandlerFunc(s.handlePoolDelete))
	s.registerBRC31Route(sub, "POST /pools/fallback", http.HandlerFunc(s.handlePoolFallback))
}

func (s *Server) mountPoolOwnerRoutes(wrapped http.Handler) {
	s.mux.Handle("/pools/create", wrapped)
	s.mux.Handle("/pools/publish", wrapped)
	s.mux.Handle("/pools/list", wrapped)
	s.mux.Handle("/pools/remove", wrapped)
	s.mux.Handle("/pools/delete", wrapped)
	s.mux.Handle("/pools/fallback", wrapped)
}

// decodePoolJSON reads a JSON object; an empty body is an empty object.
func decodePoolJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_REQUEST", "The request body could not be read.")
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_REQUEST", "The request body is not a valid pool request.")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_REQUEST", "The request body is not a valid pool request.")
		return false
	}
	return true
}

// decodeBase64Items decodes opaque items; ok is false (with the answer
// written) when one is not valid base64.
func decodeBase64Items(w http.ResponseWriter, encoded []string) ([][]byte, bool) {
	items := make([][]byte, 0, len(encoded))
	for _, e := range encoded {
		raw, err := base64.StdEncoding.DecodeString(e)
		if err != nil {
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_ITEM", "An item must be non-empty base64 within the item size limit.")
			return nil, false
		}
		items = append(items, raw)
	}
	return items, true
}

func (s *Server) handlePoolCreate(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	if !s.senderCertificateAllowed(r.Context(), owner) {
		writeCodedError(w, http.StatusForbidden, "ERR_SENDER_CERTIFICATE_REQUIRED", "A valid sender certificate is required.")
		return
	}
	var req struct{}
	if !decodePoolJSON(w, r, &req, maxPoolSmallBody) {
		return
	}
	view, err := store.CreatePool(owner)
	if err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "pool": view})
}

func (s *Server) handlePoolPublish(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Pool  string   `json:"pool"`
		Items []string `json:"items"`
	}
	if !decodePoolJSON(w, r, &req, maxPoolOwnerBody) {
		return
	}
	items, ok := decodeBase64Items(w, req.Items)
	if !ok {
		return
	}
	ids, err := store.PublishItems(owner, req.Pool, items)
	if err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	poolItemsPublished.Add(uint64(len(ids)))
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "item_ids": ids})
}

func (s *Server) handlePoolList(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Pool string `json:"pool,omitempty"`
	}
	if !decodePoolJSON(w, r, &req, maxPoolSmallBody) {
		return
	}
	if req.Pool != "" {
		detail, err := store.PoolItems(owner, req.Pool)
		if err != nil {
			s.writePoolOwnerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "success", "pool": detail})
		return
	}
	pools, err := store.ListPools(owner)
	if err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "pools": pools})
}

func (s *Server) handlePoolRemoveItem(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Pool string `json:"pool"`
		Item string `json:"item"`
	}
	if !decodePoolJSON(w, r, &req, maxPoolSmallBody) {
		return
	}
	if err := store.DeleteItem(owner, req.Pool, req.Item); err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "removed": true})
}

func (s *Server) handlePoolDelete(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Pool string `json:"pool"`
	}
	if !decodePoolJSON(w, r, &req, maxPoolSmallBody) {
		return
	}
	if err := store.DeletePool(owner, req.Pool); err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "deleted": true})
}

// handlePoolFallback sets the pool's one reusable item (item, base64) or
// clears it (clear true). Exactly one of the two.
func (s *Server) handlePoolFallback(w http.ResponseWriter, r *http.Request) {
	store, owner, ok := s.queueOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Pool  string  `json:"pool"`
		Item  *string `json:"item,omitempty"`
		Clear bool    `json:"clear,omitempty"`
	}
	if !decodePoolJSON(w, r, &req, maxPoolOwnerBody) {
		return
	}
	if (req.Item == nil) == !req.Clear {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_REQUEST", "Send exactly one of item or clear.")
		return
	}
	var item []byte
	if req.Item != nil {
		decoded, ok := decodeBase64Items(w, []string{*req.Item})
		if !ok {
			return
		}
		item = decoded[0]
	}
	if err := store.SetFallback(owner, req.Pool, item); err != nil {
		s.writePoolOwnerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "fallback": item != nil})
}

func (s *Server) writePoolOwnerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, capbox.ErrPoolNotFound), errors.Is(err, capbox.ErrNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_POOL_NOT_FOUND", "No pool or item with that ID belongs to this identity.")
	case errors.Is(err, capbox.ErrPoolLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_POOL_LIMIT", "This identity has reached its pool limit.")
	case errors.Is(err, capbox.ErrPoolFull):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_POOL_FULL", "The pool would exceed its item or byte limit.")
	case errors.Is(err, capbox.ErrPoolStoreFull):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_POOL_STORE_FULL", "Node pool store is full.")
	case errors.Is(err, capbox.ErrItemInvalid), errors.Is(err, capbox.ErrItemTooLarge):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_ITEM", "An item must be non-empty base64 within the item size limit.")
	case errors.Is(err, capbox.ErrTollScriptInvalid):
		writeCodedError(w, http.StatusBadRequest, "ERR_TOLL_SCRIPT_INVALID", "An active toll pool accepts only BRC-29 key IDs, each held once.")
	case errors.Is(err, capbox.ErrOwnerSuspended):
		writeCodedError(w, http.StatusForbidden, "ERR_OWNER_SUSPENDED", "The node operator has suspended this identity's pools.")
	case errors.Is(err, capbox.ErrInvalidOwner):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_POOL_REQUEST", "The request is not valid.")
	default:
		s.logger.Error("pool owner request failed", "error_class", errclass.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The pool request could not be completed.")
	}
}
