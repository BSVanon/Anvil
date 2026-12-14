package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type adminSiteLimitsResponse struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	gateway.SiteScopeLimits
}

func (s *Server) handleAdminSiteLimitsPut(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.SiteLimitsFile == "" {
		writeError(w, http.StatusServiceUnavailable, "site limits unavailable")
		return
	}
	entry, err := sitesfile.ParseEntry(r.PathValue("entry"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid site entry")
		return
	}
	var limits gateway.SiteScopeLimits
	if err := decodeAdminJSON(w, r, &limits); err != nil {
		writeAdminDecodeError(w, err, "invalid scope limits")
		return
	}
	if limits.Empty() {
		writeError(w, http.StatusBadRequest, "at least one scope limit is required")
		return
	}
	if err := gateway.ValidateSiteScopeLimits(limits); err != nil {
		writeError(w, http.StatusBadRequest, "scope limit outside allowed range")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	if !s.adminSiteExistsLocked(r, entry) {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusNotFound, "site not configured")
		return
	}
	err = gateway.SetSiteLimits(s.admin.cfg.SiteLimitsFile, entry, limits)
	s.admin.adminMu.Unlock()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "site limits unavailable")
		return
	}
	s.reloadAdminSites()
	writeJSON(w, http.StatusOK, adminSiteLimitsResponse{Kind: entry.Kind, Value: entry.Value, SiteScopeLimits: limits})
}

func (s *Server) handleAdminSiteLimitsDelete(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.SiteLimitsFile == "" {
		writeError(w, http.StatusServiceUnavailable, "site limits unavailable")
		return
	}
	if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid scope limits")
		return
	}
	entry, err := sitesfile.ParseEntry(r.PathValue("entry"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid site entry")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	removed, err := gateway.RemoveSiteLimits(s.admin.cfg.SiteLimitsFile, entry)
	s.admin.adminMu.Unlock()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "site limits unavailable")
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "site scope limits not configured")
		return
	}
	s.reloadAdminSites()
	writeJSON(w, http.StatusOK, map[string]bool{"cleared": true})
}

// The admin mutation lock held by the caller keeps the source list stable
// against another admin write while this check runs.
func (s *Server) adminSiteExistsLocked(r *http.Request, target sitesfile.Entry) bool {
	entries, err := s.adminSiteEntries(r.Context())
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Kind == target.Kind && entry.Value == target.Value {
			return true
		}
	}
	return false
}
