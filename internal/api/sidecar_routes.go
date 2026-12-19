package api

import (
	"net/http"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// SetSidecars installs the daemon's registry before the server starts.
func (s *Server) SetSidecars(registry *sidecar.Registry) {
	s.sidecars = registry
}

func (s *Server) SetSidecarPaymentEvents(events *sidecar.Journal) {
	if s.paymentGate != nil {
		s.paymentGate.SetSidecarEvents(events)
	}
}

// Only claim configured names, leaving unknown paths (including OPTIONS)
// to the existing mux and its preflight handling.
func (s *Server) serveSidecar(w http.ResponseWriter, r *http.Request) bool {
	if s.sidecars == nil || !strings.HasPrefix(r.URL.Path, "/svc/") {
		return false
	}
	name, _ := sidecar.SplitPath(r.URL)
	entry, ok := s.sidecars.Get(name)
	if !ok {
		return false
	}
	methods := make([]string, 0, len(entry.Methods)+1)
	for _, method := range [...]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if slices.Contains(entry.Methods, method) {
			methods = append(methods, method)
		}
	}
	methods = append(methods, http.MethodOptions)
	s.openPublicWithMethods(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(entry.Methods, r.Method) {
			w.Header().Set("Allow", strings.Join(entry.Methods, ", "))
			writeCodedError(w, http.StatusMethodNotAllowed, "ERR_SIDECAR_METHOD_NOT_ALLOWED", "Sidecar method not allowed.")
			return
		}
		var failure *sidecar.Failure
		if entry.Auth == "brc31" || entry.PriceSats > 0 {
			failure = sidecar.Unavailable(http.StatusServiceUnavailable)
		} else {
			failure = s.sidecars.Forward(w, r, entry, sidecar.Caller{IdentityKey: "unknown"})
		}
		if failure != nil {
			if failure.Status == http.StatusBadRequest {
				routeguard.Refuse(w, r)
				r.Body = nil // Skip the server's unread-body probe for a rejected target.
			}
			writeCodedError(w, failure.Status, failure.Code, failure.Description)
		}
	}, strings.Join(methods, ", "))(w, r)
	return true
}

func stripSidecarHeaders(headers http.Header) {
	prefix := strings.ToLower(sidecar.HeaderPrefix)
	for key := range headers {
		if strings.HasPrefix(strings.ToLower(key), prefix) {
			delete(headers, key)
		}
	}
}
