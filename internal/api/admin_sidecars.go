package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

func sidecarDiagnostics(registry *sidecar.Registry) []sidecar.Diagnostic {
	if registry == nil {
		return nil
	}
	entries := registry.OperatorEntries()
	rows := make([]sidecar.Diagnostic, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, sidecar.Diagnostic{Name: entry.Name, OperatorHealth: entry.OperatorHealth})
	}
	return rows
}

func (s *Server) handleAdminSidecars(w http.ResponseWriter, _ *http.Request) {
	entries := make([]sidecar.OperatorEntry, 0)
	if s.sidecars != nil {
		entries = s.sidecars.OperatorEntries()
	}
	writeJSON(w, http.StatusOK, map[string]any{"sidecars": entries})
}

func (s *Server) handleAdminSidecarWrite(w http.ResponseWriter, r *http.Request) {
	if s.sidecars == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_SIDECAR_WRITE_REJECTED", "Sidecar registry unavailable.")
		return
	}
	name := r.PathValue("name")
	var entry sidecar.Entry
	if r.Method == http.MethodDelete {
		if err := drainAdminBody(w, r); err != nil {
			writeAdminDecodeError(w, err, "invalid request body")
			return
		}
	} else {
		var raw json.RawMessage
		if err := decodeAdminJSON(w, r, &raw); err != nil {
			writeAdminDecodeError(w, err, "invalid sidecar entry")
			return
		}
		if !utf8.Valid(raw) {
			writeError(w, http.StatusBadRequest, "invalid sidecar entry")
			return
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			writeSidecarAdminError(w, err)
			return
		}
		if r.Method == http.MethodPut && entry.Name != name {
			writeError(w, http.StatusBadRequest, "sidecar name must match the route")
			return
		}
		name = entry.Name
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	var err error
	switch r.Method {
	case http.MethodPost:
		err = s.sidecars.Add(entry)
	case http.MethodPut:
		err = s.sidecars.Set(entry)
	case http.MethodDelete:
		err = s.sidecars.Remove(name)
	}
	s.admin.adminMu.Unlock()
	if errors.Is(err, sidecar.ErrRepairPending) {
		writeJSON(w, http.StatusAccepted, map[string]string{"name": name, "status": "repair_pending", "code": "ERR_SIDECAR_REPAIR_PENDING"})
		return
	}
	if err != nil {
		writeSidecarAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": name})
}

func writeSidecarAdminError(w http.ResponseWriter, err error) {
	var binding *sidecar.BindingError
	reason, validation := sidecar.ValidationReason(err)
	switch {
	case errors.Is(err, sidecar.ErrRegistryConflict):
		writeCodedError(w, http.StatusConflict, "ERR_SIDECAR_REGISTRY_CONFLICT", "Sidecar registry changed during the write.")
	case errors.As(err, &binding):
		writeError(w, http.StatusBadRequest, binding.OperatorReason())
	case sidecar.IsStorageError(err), sidecar.IsRegistryRejection(err):
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_SIDECAR_WRITE_REJECTED", "Sidecar registry unavailable.")
	case errors.Is(err, sidecar.ErrInvalidHeaders):
		writeCodedError(w, http.StatusBadRequest, sidecar.InvalidHeadersCode, "Invalid sidecar header list.")
	case errors.Is(err, sidecar.ErrInvalidStream):
		writeCodedError(w, http.StatusBadRequest, sidecar.InvalidStreamCode, "Invalid sidecar stream configuration.")
	case validation:
		writeError(w, http.StatusBadRequest, reason)
	default:
		writeError(w, http.StatusBadRequest, "invalid sidecar registry")
	}
}
