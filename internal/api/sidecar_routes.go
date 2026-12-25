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
	s.pruneSidecarWatches(registry)
}

func (s *Server) SetSidecarPaymentEvents(events *sidecar.Journal) {
	if s.paymentGate != nil {
		s.paymentGate.SetSidecarEvents(events)
	}
}

// Only claim configured names, leaving unknown paths (including OPTIONS)
// to the existing mux and its preflight handling. An auth=brc31 entry runs
// on the BRC-31 sub-mux (sidecar_brc31.go); on a node without BRC-31 (no
// node wallet) it answers 503 here.
func (s *Server) serveSidecar(w http.ResponseWriter, r *http.Request) bool {
	if s.sidecars == nil || !strings.HasPrefix(r.URL.Path, "/svc/") {
		return false
	}
	if hasScopedCall(r) {
		writeCodedError(w, http.StatusUnauthorized, "ERR_SIDECAR_AUTH", "Sidecar authentication required.")
		return true
	}
	name, _ := sidecar.SplitPath(r.URL)
	entry, ok := s.sidecars.Get(name)
	if !ok {
		return false
	}
	if entry.Auth == "brc31" && s.sidecarBRC31 != nil {
		keepSidecarConnection(r)
		s.sidecarBRC31.ServeHTTP(w, withSidecarEntry(r, entry))
		return true
	}
	methods := append(sidecarMethods(entry), http.MethodOptions)
	s.openPublicWithMethods(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(entry.Methods, r.Method) {
			writeSidecarMethodNotAllowed(w, entry)
			return
		}
		if entry.Auth == "brc31" {
			writeSidecarFailure(w, r, sidecar.Unavailable(http.StatusServiceUnavailable))
			return
		}
		s.serveSidecarEntry(w, holdUnverifiedPaymentForm(r, entry), entry) // payment_multipart_shape.go
	}, strings.Join(methods, ", "))(w, r)
	return true
}

func (s *Server) serveSidecarUpgrade(w http.ResponseWriter, r *http.Request, entry sidecar.Entry) bool {
	if (!entry.WebSocket && entry.Stream != sidecar.StreamResponse) || !sidecar.WebSocketRequested(r) {
		return false
	}
	if failure := s.sidecars.TunnelWebSocket(w, r, entry); failure != nil {
		writeSidecarFailure(w, r, failure)
	}
	return true
}

// sidecarMethods is the entry's methods in a fixed order.
func sidecarMethods(entry sidecar.Entry) []string {
	methods := make([]string, 0, len(entry.Methods)+1)
	for _, method := range [...]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if slices.Contains(entry.Methods, method) {
			methods = append(methods, method)
		}
	}
	return methods
}

func writeSidecarMethodNotAllowed(w http.ResponseWriter, entry sidecar.Entry) {
	w.Header().Set("Allow", strings.Join(entry.Methods, ", "))
	writeCodedError(w, http.StatusMethodNotAllowed, "ERR_SIDECAR_METHOD_NOT_ALLOWED", "Sidecar method not allowed.")
}

func writeSidecarFailure(w http.ResponseWriter, r *http.Request, failure *sidecar.Failure) {
	if unverifiedPaymentFormRefused(r) {
		writeCodedError(w, http.StatusBadRequest, "ERR_MALFORMED_PAYMENT", "A BRC-118 payment form cannot be verified on this route.")
		return
	}
	if failure.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if failure.Status == http.StatusBadRequest {
		routeguard.Refuse(w, r)
		r.Body = nil // Skip the server's unread-body probe for a rejected target.
	}
	writeCodedError(w, failure.Status, failure.Code, failure.Description)
}

func stripSidecarHeaders(headers http.Header) {
	prefix := strings.ToLower(sidecar.HeaderPrefix)
	for key := range headers {
		if strings.HasPrefix(strings.ToLower(key), prefix) {
			delete(headers, key)
		}
	}
}
