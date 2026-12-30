package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// Operator suspend for capability boxes: GET /admin/boxes, POST
// /admin/boxes/suspend and POST /admin/boxes/resume, with CLI parity in
// `anvil box list|info|suspend|resume`. These read box metadata only, never a
// message, and suspending leaves stored messages in place until their TTL.
// A claim pool ID works too: GET /admin/boxes?pool=ID shows the pool's owner,
// item count and bytes, and suspend and resume take {"pool": ID}.

type adminBoxTarget struct {
	Box   string `json:"box,omitempty"`
	Owner string `json:"owner,omitempty"`
	Pool  string `json:"pool,omitempty"`
}

func (s *Server) handleAdminBoxes(w http.ResponseWriter, r *http.Request) {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return
	}
	if id := strings.ToLower(r.URL.Query().Get("pool")); id != "" {
		s.writeAdminPool(w, store, id)
		return
	}
	list, err := store.AdminList()
	if err != nil {
		s.logger.Error("admin box list failed", "error_class", errclass.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The box list could not be read.")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// writeAdminPool answers GET /admin/boxes?pool=ID: the pool's owner, item
// count and bytes. It never holds an item.
func (s *Server) writeAdminPool(w http.ResponseWriter, store *capbox.Store, id string) {
	pool, err := store.AdminPool(id)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"pool": pool})
	case errors.Is(err, capbox.ErrPoolNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_POOL_NOT_FOUND", "No pool with that ID exists on this node.")
	default:
		s.logger.Error("admin pool read failed", "error_class", netguard.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The pool could not be read.")
	}
}

func (s *Server) handleAdminBoxesSuspend(w http.ResponseWriter, r *http.Request) {
	s.adminBoxesSet(w, r, true)
}

func (s *Server) handleAdminBoxesResume(w http.ResponseWriter, r *http.Request) {
	s.adminBoxesSet(w, r, false)
}

func (s *Server) adminBoxesSet(w http.ResponseWriter, r *http.Request, suspend bool) {
	var target adminBoxTarget
	if err := decodeAdminJSON(w, r, &target); err != nil {
		writeAdminDecodeError(w, err, "invalid box target")
		return
	}
	target.Box, target.Owner, target.Pool = strings.ToLower(target.Box), strings.ToLower(target.Owner), strings.ToLower(target.Pool)
	named := 0
	for _, name := range []string{target.Box, target.Owner, target.Pool} {
		if name != "" {
			named++
		}
	}
	if named != 1 {
		writeError(w, http.StatusBadRequest, "name exactly one of box, owner or pool")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	store := s.queueStore()
	if store == nil {
		s.admin.adminMu.Unlock()
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return
	}
	var err error
	switch {
	case target.Pool != "" && suspend:
		err = store.SuspendPool(target.Pool)
	case target.Pool != "":
		err = store.ResumePool(target.Pool)
	case target.Box != "" && suspend:
		err = store.SuspendBox(target.Box)
	case target.Box != "":
		err = store.ResumeBox(target.Box)
	case suspend:
		err = store.SuspendOwner(target.Owner)
	default:
		err = store.ResumeOwner(target.Owner)
	}
	s.admin.adminMu.Unlock()
	switch {
	case err == nil:
		answer := map[string]any{"status": "success", "box": target.Box, "owner": target.Owner, "suspended": suspend}
		if target.Pool != "" {
			answer["pool"] = target.Pool
		}
		writeJSON(w, http.StatusOK, answer)
	case errors.Is(err, capbox.ErrNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUE_NOT_FOUND", "No box with that ID exists on this node.")
	case errors.Is(err, capbox.ErrPoolNotFound):
		writeCodedError(w, http.StatusNotFound, "ERR_POOL_NOT_FOUND", "No pool with that ID exists on this node.")
	case errors.Is(err, capbox.ErrInvalidOwner):
		writeError(w, http.StatusBadRequest, "owner must be a compressed public key")
	default:
		s.logger.Error("admin box change failed", "error_class", errclass.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The box change could not be saved.")
	}
}
