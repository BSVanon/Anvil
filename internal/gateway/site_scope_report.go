package gateway

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

var (
	// ErrSiteUnknown means the requested entry is not in the live allowlist.
	ErrSiteUnknown = errors.New("gateway site is not configured")
	// ErrSiteUnresolved means a configured domain has no current _ordfs value.
	ErrSiteUnresolved = errors.New("gateway site is unresolved")
	// ErrScopeScanning means the shared detached scope scan did not finish in time.
	ErrScopeScanning = errors.New("gateway scope scan is still running")
)

// ScopeReport is the complete, operator-only view of the scope a site serves.
type ScopeReport struct {
	Entry      string                `json:"entry"`
	Kind       string                `json:"kind"`
	Origin     string                `json:"origin"`
	Latest     string                `json:"latest"`
	Pinned     bool                  `json:"pinned"`
	Versions   []string              `json:"versions"`
	Scope      ScopeReportScope      `json:"scope"`
	Limits     ScopeReportLimits     `json:"limits"`
	SiteMap    ScopeReportSiteMap    `json:"site_map"`
	SiteConfig ScopeReportSiteConfig `json:"site_config"`
}

// ScopeReportSiteMap says whether the effective latest version is a site map
// (ord-fs/json) and whether it is valid. Error is a fixed reason, never raw
// fetch text.
type ScopeReportSiteMap struct {
	Present bool   `json:"present"`
	Valid   bool   `json:"valid"`
	Entries int    `json:"entries"`
	Error   string `json:"error"`
}

type ScopeReportSiteConfig struct {
	Present   bool     `json:"present"`
	Applied   bool     `json:"applied"`
	Reason    string   `json:"reason"`
	Fallbacks int      `json:"fallbacks"`
	Headers   []string `json:"headers"`
	Issues    []string `json:"issues"`
}

type ScopeReportScope struct {
	State        string   `json:"state"`
	TruncatedBy  []string `json:"truncated_by"`
	Total        int      `json:"total"`
	BytesFetched int64    `json:"bytes_fetched"`
	Outpoints    []string `json:"outpoints"`
}

type ScopeReportLimits struct {
	MaxDepth     int    `json:"max_depth"`
	MaxOutpoints int    `json:"max_outpoints"`
	MaxBytes     int64  `json:"max_bytes"`
	Source       string `json:"source"`
}

// ScopeReport resolves entry as site serving does, then joins its cached or
// in-flight content-scope scan. wait bounds only this caller's wait, never
// the shared detached scan.
func (sh *SiteHandler) ScopeReport(ctx context.Context, entry sitesfile.Entry, wait time.Duration) (ScopeReport, error) {
	origin, pin, limits, source, err := sh.scopeReportSite(ctx, entry)
	if err != nil {
		return ScopeReport{}, err
	}
	latest, err := NewPinnedVersions(sh.versions, origin, pin).Latest(origin)
	if err != nil {
		return ScopeReport{}, err
	}
	if wait <= 0 {
		return ScopeReport{}, ErrScopeScanning
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	result, ready := sh.scope.scopeWithLimitsWait(waitCtx, origin, latest, limits)
	if !ready || result == nil {
		return ScopeReport{}, ErrScopeScanning
	}
	outpoints := result.outpoints()
	truncated := make([]string, 0, len(result.truncatedBy))
	for _, name := range []string{"bytes", "depth", "outpoints"} {
		if result.truncatedBy[name] {
			truncated = append(truncated, name)
		}
	}
	versions := []string{origin}
	if history, ok := sh.versions.(versionHistory); ok {
		if found := history.History(origin); len(found) > 0 {
			versions = append([]string(nil), found...)
		}
	}
	state := "complete"
	if !result.complete {
		state = "incomplete"
	}
	loaded := sh.siteMaps.load(ctx, latest)
	siteMap := loaded.status()
	return ScopeReport{
		Entry: entry.Value, Kind: entry.Kind, Origin: origin, Latest: latest,
		Pinned: pin.Kind != "", Versions: versions,
		Scope:      ScopeReportScope{State: state, TruncatedBy: truncated, Total: len(outpoints), BytesFetched: result.bytesFetched, Outpoints: outpoints},
		Limits:     ScopeReportLimits{MaxDepth: limits.MaxDepth, MaxOutpoints: limits.MaxOutpoints, MaxBytes: limits.MaxBytes, Source: source},
		SiteMap:    ScopeReportSiteMap{Present: siteMap.Present, Valid: siteMap.Valid, Entries: siteMap.Entries, Error: siteMap.Error},
		SiteConfig: sh.scopeReportSiteConfig(waitCtx, latest, entry, loaded),
	}, nil
}

func (sh *SiteHandler) scopeReportSiteConfig(ctx context.Context, latest string, entry sitesfile.Entry, mapResult siteMapResult) ScopeReportSiteConfig {
	report := ScopeReportSiteConfig{Present: mapResult.Valid && mapResult.byPath[siteConfigMapKey] != "",
		Reason: "invalid", Headers: []string{}, Issues: []string{}}
	if sh.siteConfigs == nil {
		report.Reason = "off"
		return report
	}
	var observation *siteConfigObservation
	if entry.Kind == "domain" && mapResult.fetchError == "" && !mapResult.waitCancelled {
		observation = sh.observeSiteConfig(entry.Value, latest, entry)
	}
	if !report.Present {
		return report
	}
	config, err := sh.loadSiteConfig(ctx, latest, mapResult.byPath, entry)
	if err != nil {
		return report
	}
	sh.siteConfigIssues.finish(observation, config.Issues)
	report.Applied = config.Applied
	report.Fallbacks = len(config.Fallbacks)
	for _, header := range config.Headers {
		report.Headers = append(report.Headers, header.Name)
	}
	for _, issue := range config.Issues {
		report.Issues = append(report.Issues, issue.Code)
	}
	switch {
	case !sh.siteConfigInventory.Applies(entry, sh.siteConfigEnabled):
		report.Reason = "existing_not_enabled"
	case config.Applied && slices.Contains(sh.siteConfigEnabled, entry.Value):
		report.Reason = "enabled"
	case config.Applied:
		report.Reason = "new_site"
	}
	return report
}

func (sh *SiteHandler) scopeReportSite(ctx context.Context, entry sitesfile.Entry) (string, sitesfile.Pin, ScopeLimits, string, error) {
	snap := sh.policy.sites.Snapshot()
	if entry.Kind == "domain" {
		if !snap.HasDomain(entry.Value) {
			return "", sitesfile.Pin{}, ScopeLimits{}, "", ErrSiteUnknown
		}
		origin, pin, limits, ok := sh.policy.AllowedWithLimits(ctx, entry.Value, sh.limits)
		if !ok {
			return "", sitesfile.Pin{}, ScopeLimits{}, "", ErrSiteUnresolved
		}
		return origin, pin, limits, sh.scopeLimitSource(entry), nil
	}
	if !snap.HasOrigin(entry.Value) {
		return "", sitesfile.Pin{}, ScopeLimits{}, "", ErrSiteUnknown
	}
	return entry.Value, snap.OriginPin(entry.Value), sh.scopeLimitsFor(entry), sh.scopeLimitSource(entry), nil
}

func (sh *SiteHandler) scopeLimitsFor(entry sitesfile.Entry) ScopeLimits {
	sh.policy.limitsMu.RLock()
	override, overridden := sh.policy.limits[siteLimitKey(entry)]
	sh.policy.limitsMu.RUnlock()
	if !overridden {
		return normalizeScopeLimits(sh.limits)
	}
	return override.effective(normalizeScopeLimits(sh.limits))
}

func (sh *SiteHandler) scopeLimitSource(entry sitesfile.Entry) string {
	sh.policy.limitsMu.RLock()
	override, overridden := sh.policy.limits[siteLimitKey(entry)]
	sh.policy.limitsMu.RUnlock()
	if overridden && !override.Empty() {
		return "site"
	}
	return "node"
}
