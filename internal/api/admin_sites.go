package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type adminSiteEntry struct {
	Kind             string `json:"kind"`
	Value            string `json:"value"`
	Source           string `json:"source"`
	Pin              string `json:"pin"`
	ResolvedOutpoint string `json:"resolved_outpoint"`
	ResolutionStatus string `json:"resolution_status"`
}

func (s *Server) adminSiteFiles() []struct{ path, source string } {
	return []struct {
		path   string
		source string
	}{
		{s.admin.cfg.RootSitesFile, "operator"},
		{s.admin.cfg.OperatorSitesFile, "overlay"},
		{s.admin.cfg.RegistrationSitesFile, "registration"},
	}
}

func (s *Server) adminSiteEntries(ctx context.Context) ([]adminSiteEntry, error) {
	result := make([]adminSiteEntry, 0)
	for _, source := range s.adminSiteFiles() {
		if source.path == "" {
			continue
		}
		entries, err := sitesfile.Read(source.path)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			status := "none"
			resolved := ""
			if entry.Pin.Kind != "" {
				status = "unresolved"
				s.admin.reloadMu.RLock()
				resolve := s.admin.pinStatus
				s.admin.reloadMu.RUnlock()
				if resolve != nil {
					resolved, status = resolve(ctx, entry)
				}
			}
			result = append(result, adminSiteEntry{Kind: entry.Kind, Value: entry.Value, Source: source.source, Pin: entry.Pin.String(), ResolvedOutpoint: resolved, ResolutionStatus: status})
		}
	}
	return result, nil
}

type adminSitePinChange struct {
	Seq      *int   `json:"seq"`
	Outpoint string `json:"outpoint"`
}

func (c adminSitePinChange) parse() (sitesfile.Pin, error) {
	if (c.Seq != nil) == (c.Outpoint != "") {
		return sitesfile.Pin{}, errors.New("invalid pin selector")
	}
	if c.Seq != nil {
		return sitesfile.ParsePin("pin-seq", strconv.Itoa(*c.Seq))
	}
	return sitesfile.ParsePin("pin-outpoint", c.Outpoint)
}

func (s *Server) handleAdminSitesPin(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.OperatorSitesFile == "" {
		writeError(w, http.StatusServiceUnavailable, "sites unavailable")
		return
	}
	entry, err := sitesfile.ParseEntry(r.PathValue("entry"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid site entry")
		return
	}
	var change adminSitePinChange
	if err := decodeAdminJSON(w, r, &change); err != nil {
		writeAdminDecodeError(w, err, "invalid pin selector")
		return
	}
	pin, err := change.parse()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid pin selector")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	entries, err := s.adminSiteEntries(r.Context())
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "sites unavailable")
		return
	}
	found := false
	for _, current := range entries {
		if current.Kind == entry.Kind && current.Value == entry.Value {
			found = true
			break
		}
	}
	if !found {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusNotFound, "site not configured")
		return
	}
	err = sitesfile.SetPin(s.admin.cfg.OperatorSitesFile, entry, pin)
	s.admin.adminMu.Unlock()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "pin unavailable")
		return
	}
	s.reloadAdminSites()
	writeJSON(w, http.StatusOK, adminSiteEntry{Kind: entry.Kind, Value: entry.Value, Source: "overlay", Pin: pin.String(), ResolutionStatus: "unresolved"})
}

func (s *Server) handleAdminSitesUnpin(w http.ResponseWriter, r *http.Request) {
	if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid pin selector")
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
	entries, err := s.adminSiteEntries(r.Context())
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "sites unavailable")
		return
	}
	found := false
	for _, current := range entries {
		if current.Kind == entry.Kind && current.Value == entry.Value {
			found = true
			break
		}
	}
	if !found {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusNotFound, "site not configured")
		return
	}
	err = sitesfile.SetPin(s.admin.cfg.OperatorSitesFile, entry, sitesfile.Pin{})
	s.admin.adminMu.Unlock()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "pin unavailable")
		return
	}
	s.reloadAdminSites()
	writeJSON(w, http.StatusOK, map[string]bool{"unpinned": true})
}

func (s *Server) handleAdminSites(w http.ResponseWriter, r *http.Request) {
	entries, err := s.adminSiteEntries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "sites unavailable")
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

type adminSiteChange struct {
	Entry string `json:"entry"`
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

func (c adminSiteChange) parse() (sitesfile.Entry, error) {
	if c.Entry != "" {
		return sitesfile.ParseEntry(c.Entry)
	}
	if c.Kind == "origin" && c.Value != "" {
		value, ok := sitesfile.ValidateOrigin(c.Value)
		if ok {
			return sitesfile.Entry{Kind: "origin", Value: value}, nil
		}
	}
	if c.Kind == "domain" && c.Value != "" {
		value, ok := sitesfile.ValidateDomain(c.Value)
		if ok {
			return sitesfile.Entry{Kind: "domain", Value: value}, nil
		}
	}
	return sitesfile.Entry{}, errors.New("invalid site entry")
}

func (s *Server) handleAdminSitesAdd(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.OperatorSitesFile == "" {
		writeError(w, http.StatusServiceUnavailable, "sites unavailable")
		return
	}
	var change adminSiteChange
	if err := decodeAdminJSON(w, r, &change); err != nil {
		writeAdminDecodeError(w, err, "invalid site entry")
		return
	}
	entry, err := change.parse()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid site entry")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	if err := sitesfile.Add(s.admin.cfg.OperatorSitesFile, entry, s.admin.cfg.GatewayAPIHost); err != nil {
		s.admin.adminMu.Unlock()
		if errors.Is(err, sitesfile.ErrReservedHost) {
			writeError(w, http.StatusConflict, "site conflicts with the API host")
		} else {
			writeError(w, http.StatusConflict, "site already configured or unavailable")
		}
		return
	}
	s.admin.adminMu.Unlock()
	s.reloadAdminSites()
	writeJSON(w, http.StatusCreated, adminSiteEntry{Kind: entry.Kind, Value: entry.Value, Source: "overlay"})
}

func (s *Server) handleAdminSitesRemove(w http.ResponseWriter, r *http.Request) {
	if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid site entry")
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
	var rootEntries []sitesfile.Entry
	if s.admin.cfg.RootSitesFile != "" {
		rootEntries, err = sitesfile.Read(s.admin.cfg.RootSitesFile)
	}
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusInternalServerError, "sites unavailable")
		return
	}
	if containsSite(rootEntries, entry) {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusConflict, "root-only: use sudo anvil gateway site remove")
		return
	}
	removed, err := sitesfile.Remove(s.admin.cfg.OperatorSitesFile, entry)
	if err == nil {
		var registered bool
		registered, err = sitesfile.Remove(s.admin.cfg.RegistrationSitesFile, entry)
		removed = removed || registered
	}
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusInternalServerError, "site removal unavailable")
		return
	}
	if !removed {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusNotFound, "site not configured")
		return
	}
	s.admin.adminMu.Unlock()
	s.reloadAdminSites()
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

func containsSite(entries []sitesfile.Entry, target sitesfile.Entry) bool {
	for _, entry := range entries {
		if entry == target {
			return true
		}
	}
	return false
}
