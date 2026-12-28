package api

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const defaultSiteScopePageLimit = 1000
const maxSiteScopePageLimit = 10000
const defaultSiteScopeReportWait = 20 * time.Second

type adminSiteScopeResponse struct {
	Entry      string                        `json:"entry"`
	Kind       string                        `json:"kind"`
	Origin     string                        `json:"origin"`
	Latest     string                        `json:"latest"`
	Pinned     bool                          `json:"pinned"`
	Versions   []string                      `json:"versions"`
	Scope      adminSiteScopeResult          `json:"scope"`
	Limits     gateway.ScopeReportLimits     `json:"limits"`
	SiteMap    gateway.ScopeReportSiteMap    `json:"site_map"`
	SiteConfig gateway.ScopeReportSiteConfig `json:"site_config"`
}

type adminSiteScopeResult struct {
	State        string   `json:"state"`
	TruncatedBy  []string `json:"truncated_by"`
	Total        int      `json:"total"`
	BytesFetched int64    `json:"bytes_fetched"`
	Outpoints    []string `json:"outpoints"`
	Next         string   `json:"next"`
}

func (s *Server) handleAdminSiteScope(w http.ResponseWriter, r *http.Request) {
	entry, err := sitesfile.ParseEntry(r.PathValue("entry"))
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "site_invalid", "Site entry is invalid.")
		return
	}
	limit, after, ok := parseSiteScopePage(w, r)
	if !ok {
		return
	}
	reporter := s.gatewayScopeReporter
	if reporter == nil {
		writeCodedError(w, http.StatusNotFound, "gateway_off", "Gateway is not enabled.")
		return
	}
	wait := s.scopeReportWait
	if wait <= 0 {
		wait = defaultSiteScopeReportWait
	}
	report, err := reporter.ScopeReport(r.Context(), entry, wait)
	switch {
	case errors.Is(err, gateway.ErrSiteUnknown):
		writeCodedError(w, http.StatusNotFound, "site_unknown", "Site is not configured.")
		return
	case errors.Is(err, gateway.ErrSiteUnresolved):
		writeCodedError(w, http.StatusBadGateway, "site_unresolved", "Site could not be resolved.")
		return
	case errors.Is(err, gateway.ErrScopeScanning):
		w.Header().Set("Retry-After", "5")
		writeCodedError(w, http.StatusServiceUnavailable, "scope_scanning", "Scope scan is still running.")
		return
	case err != nil:
		s.logger.Warn("gateway site scope report failed", "error_class", netguard.ErrorClass(err))
		writeCodedError(w, http.StatusBadGateway, "site_unavailable", "Site scope is unavailable.")
		return
	}
	start := 0
	if after != "" {
		start = sort.Search(len(report.Scope.Outpoints), func(i int) bool { return report.Scope.Outpoints[i] > after })
	}
	end := min(start+limit, len(report.Scope.Outpoints))
	outpoints := append([]string{}, report.Scope.Outpoints[start:end]...)
	if outpoints == nil {
		outpoints = []string{}
	}
	next := ""
	if end < len(report.Scope.Outpoints) && len(outpoints) > 0 {
		next = outpoints[len(outpoints)-1]
	}
	truncated := append([]string{}, report.Scope.TruncatedBy...)
	if truncated == nil {
		truncated = []string{}
	}
	versions := append([]string{}, report.Versions...)
	if versions == nil {
		versions = []string{}
	}
	writeJSON(w, http.StatusOK, adminSiteScopeResponse{
		Entry: report.Entry, Kind: report.Kind, Origin: report.Origin, Latest: report.Latest,
		Pinned: report.Pinned, Versions: versions, Limits: report.Limits, SiteMap: report.SiteMap, SiteConfig: report.SiteConfig,
		Scope: adminSiteScopeResult{State: report.Scope.State, TruncatedBy: truncated, Total: report.Scope.Total,
			BytesFetched: report.Scope.BytesFetched, Outpoints: outpoints, Next: next},
	})
}

func parseSiteScopePage(w http.ResponseWriter, r *http.Request) (int, string, bool) {
	limit := defaultSiteScopePageLimit
	if raw, present := r.URL.Query()["limit"]; present {
		if len(raw) != 1 {
			writeCodedError(w, http.StatusBadRequest, "scope_page_invalid", "Scope page limit is invalid.")
			return 0, "", false
		}
		parsed, err := strconv.Atoi(raw[0])
		if err != nil || parsed <= 0 || parsed > maxSiteScopePageLimit {
			writeCodedError(w, http.StatusBadRequest, "scope_page_invalid", "Scope page limit is invalid.")
			return 0, "", false
		}
		limit = parsed
	}
	after := r.URL.Query().Get("after")
	if after != "" {
		var valid bool
		after, valid = sitesfile.ValidateOrigin(after)
		if !valid {
			writeCodedError(w, http.StatusBadRequest, "scope_page_invalid", "Scope page cursor is invalid.")
			return 0, "", false
		}
	}
	return limit, after, true
}
