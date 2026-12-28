package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// --- Data Envelope Endpoints ---

const maxPostDataBody = 1 << 20

func (s *Server) handlePostData(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "envelope store not configured")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxPostDataBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}

	env, err := envelope.UnmarshalEnvelope(body)
	if err != nil {
		s.logger.Debug("invalid envelope JSON", "error_class", netguard.ErrorClass(err))
		writeError(w, http.StatusBadRequest, "invalid envelope JSON")
		return
	}

	if !s.allowEnvelopePost(w, r, env) {
		return
	}
	if err := s.envelopeStore.Ingest(env); err != nil {
		s.logger.Debug("envelope rejected", "error_class", netguard.ErrorClass(err))
		if writeIngestFault(w, err) {
			return
		}
		writeError(w, http.StatusUnprocessableEntity, "envelope rejected")
		return
	}

	// Catalog dedup: one entry per publisher per topic. Latest wins.
	if env.Topic == "anvil:catalog" && env.Durable {
		if n := s.envelopeStore.DeduplicateDurable(env); n > 0 {
			s.logger.Info("catalog dedup: removed older entries", "removed", n)
		}
	}

	if s.gossipMgr != nil {
		s.gossipMgr.BroadcastEnvelope(env)
	}

	// Notify SSE subscribers (local POST)
	s.sseHub.notify(env)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"accepted": true,
		"topic":    env.Topic,
		"durable":  env.Durable,
		"key":      env.Key(),
	})
}

func (s *Server) allowEnvelopePost(w http.ResponseWriter, r *http.Request, env *envelope.Envelope) bool {
	if !s.sidecars.EnvelopeTopicBound(env.Topic) {
		return true
	}
	if err := env.Validate(); err != nil || s.envelopeStore.FutureDated(env.Timestamp) {
		writeError(w, http.StatusUnprocessableEntity, "envelope rejected")
		return false
	}
	err := sidecar.ErrEnvelopeTooLarge
	if env.FitsFilterRequest() {
		err = s.sidecars.AdmitEnvelope(r.Context(), env.Topic, env.MarshalForFilter)
	}
	switch {
	case errors.Is(err, sidecar.ErrEnvelopeTooLarge):
		// Permanent: the same envelope can never pass, so no Retry-After.
		writeCodedError(w, http.StatusRequestEntityTooLarge, sidecar.EnvelopeTooLargeCode, sidecar.EnvelopeTooLargeMessage)
		return false
	case err != nil:
		w.Header().Set("Retry-After", "3")
		writeCodedError(w, http.StatusServiceUnavailable, sidecar.FilterUnavailableCode, sidecar.FilterUnavailableMessage)
		return false
	}
	return true
}
