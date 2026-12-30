package config

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/ordtrack"
)

// WatchSiteConfig describes an operator's site and its expected gateway addresses.
type WatchSiteConfig struct {
	Name   string   `toml:"name"`
	Addrs  []string `toml:"addrs"`
	Origin string   `toml:"origin,omitempty"`
	Paths  []string `toml:"paths"`
}

var (
	errWatchSites     = errclass.Fixed("ops.watch_sites lists at most 16 sites and 128 addresses in total")
	ErrWatchSiteName  = errclass.Fixed("ops.watch_sites name must be a unique lowercase DNS name with at least two labels")
	errWatchSiteAddrs = errclass.Fixed("ops.watch_sites addrs must list 1 to 8 unique unicast IP literals")
	errWatchOrigin    = errclass.Fixed("ops.watch_sites origin must be a txid_vout outpoint")
	errWatchSitePaths = errclass.Fixed("ops.watch_sites paths must list at most 64 map keys of 1 to 512 bytes without a leading slash or control characters")
	errWatchDoH       = errclass.Fixed("ops.watch_doh must list at most 8 unique https URLs without userinfo, query or fragment and with ports in 1-65535")
)

func defaultOpsConfig() OpsConfig {
	return OpsConfig{
		RootObservation:   true,
		WatchInterval:     "15m",
		WatchFilesPerPass: 32,
		WatchVersionHold:  "24h",
	}
}

func (o OpsConfig) WatchIntervalDuration() time.Duration { return durationValue(o.WatchInterval) }

func (o OpsConfig) WatchVersionHoldDuration() time.Duration {
	return durationValue(o.WatchVersionHold)
}

func finalizeOpsWatch(o *OpsConfig) error {
	if err := validateDuration("ops.watch_interval", o.WatchInterval, 5*time.Minute, 24*time.Hour); err != nil {
		return err
	}
	if err := validateInt("ops.watch_files_per_pass", o.WatchFilesPerPass, 1, 512); err != nil {
		return err
	}
	if err := validateDuration("ops.watch_version_hold", o.WatchVersionHold, time.Hour, 720*time.Hour); err != nil {
		return err
	}
	if len(o.WatchSites) > 16 {
		return errWatchSites
	}
	names := make(map[string]bool, len(o.WatchSites))
	for i := range o.WatchSites {
		site := &o.WatchSites[i]
		if names[site.Name] || !strings.Contains(site.Name, ".") || !validLowerDNSName(site.Name, 253) {
			return ErrWatchSiteName
		}
		names[site.Name] = true
		if err := finalizeWatchSite(site); err != nil {
			return err
		}
	}
	// The site and per-site address caps jointly limit the list to 128 addresses.
	return validateWatchDoH(o.WatchDoH)
}

func finalizeWatchSite(site *WatchSiteConfig) error {
	if len(site.Addrs) == 0 || len(site.Addrs) > 8 {
		return errWatchSiteAddrs
	}
	addrs := make(map[netip.Addr]bool, len(site.Addrs))
	for i, raw := range site.Addrs {
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" {
			return errWatchSiteAddrs
		}
		ip = ip.Unmap()
		if addrs[ip] ||
			!(ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
			return errWatchSiteAddrs
		}
		addrs[ip] = true
		site.Addrs[i] = ip.String()
	}
	if site.Origin != "" {
		if len(site.Origin) <= 64 || site.Origin[64] != '_' {
			return errWatchOrigin
		}
		origin, ok := ordtrack.NormalizeOutpoint(site.Origin)
		if !ok {
			return errWatchOrigin
		}
		site.Origin = origin
	}
	if site.Paths == nil {
		site.Paths = []string{"index.html"}
	}
	if len(site.Paths) > 64 {
		return errWatchSitePaths
	}
	for _, path := range site.Paths {
		if len(path) == 0 || len(path) > 512 || path[0] == '/' || strings.ContainsFunc(path, unicode.IsControl) {
			return errWatchSitePaths
		}
	}
	return nil
}

func validateWatchDoH(endpoints []string) error {
	if len(endpoints) > 8 {
		return errWatchDoH
	}
	type endpoint struct {
		host string
		port uint64
		path string
	}
	seen := make(map[endpoint]bool, len(endpoints))
	for _, raw := range endpoints {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") {
			return errWatchDoH
		}
		port := uint64(443)
		if explicit := u.Port(); explicit != "" {
			port, err = strconv.ParseUint(explicit, 10, 16)
			if err != nil || port == 0 {
				return errWatchDoH
			}
		}
		key := endpoint{strings.ToLower(u.Hostname()), port, u.EscapedPath()}
		if key.path == "" {
			key.path = "/"
		}
		if seen[key] {
			return errWatchDoH
		}
		seen[key] = true
	}
	return nil
}
