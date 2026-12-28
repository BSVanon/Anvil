package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// GatewayConfig configures gateway mode: serving a publisher's own domain
// whose content lives entirely on-chain, resolved through the ORDFS
// custom-domain convention (a DNS TXT record naming a 1Sat origin). See
// internal/gateway for the mechanism this drives; this struct only carries
// the operator-facing settings — version tracking and TLS both read
// these same fields rather than adding their own copies.
type GatewayConfig struct {
	// Enabled turns gateway serving on. Off (the default) is a standard
	// node: byte-for-byte today's behaviour — no Router is even
	// constructed, and the sites file is never read.
	Enabled bool `toml:"enabled"`

	// APIHost is the Host header that reaches this node's own API once
	// gateway mode is on. Left unset, Load resolves it from [node]
	// public_url's named host — overlay federation calls this node at
	// public_url, so the two must agree, and a gateway node that sets
	// only a named public_url (not api_host) gets a working default for free.
	// If [gateway] is enabled and neither is set and APIIPs is empty,
	// Load fails: Router has no wildcard any more (an empty APIHost
	// matches no name, and an empty APIIPs matches no address), so a
	// gateway with neither would be unreachable at its own API except
	// from a loopback Host. If both names are set and their hosts disagree,
	// Load also fails, since federation would 404 against whichever one
	// Router isn't using. An IP-only gateway can leave APIHost empty.
	// See finalizeGateway.
	APIHost string `toml:"api_host"`

	// APIIPs are the gateway's public IP literals, canonicalized by Load.
	APIIPs []string `toml:"api_ips,omitempty"`

	IPTLS           string `toml:"ip_tls,omitempty"`
	IPACMEDirectory string `toml:"ip_acme_directory"`
	IPACMEProfile   string `toml:"ip_acme_profile"`

	// SitesFile is the allowlist of domains and/or origins this gateway
	// serves (internal/gateway's Allowlist). Unset defaults, in Load, to
	// "gateway-sites.conf" next to this node's own config file.
	SitesFile string `toml:"sites_file"`

	// SiteConfig controls whether site map config files apply after restart.
	SiteConfig string `toml:"site_config"`
	// SiteConfigSites explicitly enables existing sites after restart.
	SiteConfigSites []string `toml:"site_config_sites"`

	// TXTCacheTTL is how long a positive _ordfs TXT answer is cached, in
	// seconds. 0 or unset → default 300 (5m).
	TXTCacheTTL int `toml:"txt_cache_ttl"`

	// TXTStaleGrace is how long a site keeps serving its last good TXT
	// answer after the resolver starts erroring, in seconds. 0 or unset →
	// default 86400 (24h).
	TXTStaleGrace int `toml:"txt_stale_grace"`

	// RootMaxAge is the Cache-Control max-age, in seconds, for a site's
	// "/" — short, because the answer changes on every publisher update.
	// 0 or unset → default 60.
	RootMaxAge int `toml:"root_max_age"`

	// ContentScope is "" (defaults to "site"), "site" (internal/gateway's
	// reference-reachability check) or "any" (today's unrestricted
	// /content/ behaviour). Load rejects anything else
	// outright rather than silently falling back to "site".
	ContentScope string `toml:"content_scope"`

	// HTTPSListen is the address the TLS listener binds. Default ":443".
	// Active only when Enabled — with gateway off, nothing listens here.
	HTTPSListen string `toml:"https_listen"`

	// HTTPListen is the address the plain-HTTP listener binds: ACME
	// http-01 tokens and a 308 redirect to https for every other allowed
	// host. Default ":80". Active only when Enabled.
	HTTPListen string `toml:"http_listen"`

	// ACMEDirectory is the ACME directory URL the autocert.Manager talks
	// to. Default: Let's Encrypt production — the same value as
	// golang.org/x/crypto/acme/autocert.DefaultACMEDirectory, kept as a
	// literal here rather than importing autocert just for one constant
	// (internal/gateway's own tests pin the two values equal).
	ACMEDirectory string `toml:"acme_directory"`

	// ACMEEmail is the optional contact address autocert registers with
	// the ACME account. Unset means no contact is sent.
	ACMEEmail string `toml:"acme_email"`

	// AcceptTOS must be true before the autocert.Manager will ever
	// attempt issuance (autocert.Manager.Prompt stays nil otherwise).
	// Left false — the default — issuance fails with a clear "missing
	// Manager.Prompt" error on every attempt, and doctor reports a
	// gateway that needs it. There is no implicit agreement to a CA's
	// terms of service.
	AcceptTOS               bool    `toml:"acme_accept_tos"`
	TXTRatePerSec           float64 `toml:"txt_rate_per_sec"`
	TXTRateBurst            int     `toml:"txt_rate_burst"`
	SiteRatePerSec          float64 `toml:"site_rate_per_sec"`
	SiteRateBurst           int     `toml:"site_rate_burst"`
	TXTLookupTimeout        string  `toml:"txt_lookup_timeout"`
	TXTNegativeTTL          string  `toml:"txt_negative_ttl"`
	TXTCacheEntries         int     `toml:"txt_cache_entries"`
	ScopeScanTimeout        string  `toml:"scope_scan_timeout"`
	ScopeRetryTTL           string  `toml:"scope_retry_ttl"`
	ScopeMaxDepth           int     `toml:"scope_max_depth"`
	ScopeMaxOutpoints       int     `toml:"scope_max_outpoints"`
	ScopeMaxBytes           int64   `toml:"scope_max_bytes"`
	IndexMaxOrigins         int     `toml:"index_max_origins"`
	IndexMaxOutpoints       int     `toml:"index_max_outpoints"`
	IndexPollInterval       string  `toml:"index_poll_interval"`
	RegistrationPerIdentity int     `toml:"registration_per_identity"`
	RegistrationTotal       int     `toml:"registration_total"`
}

func (c GatewayConfig) TXTLookupTimeoutDuration() time.Duration {
	return durationValue(c.TXTLookupTimeout)
}
func (c GatewayConfig) TXTNegativeTTLDuration() time.Duration { return durationValue(c.TXTNegativeTTL) }
func (c GatewayConfig) ScopeScanTimeoutDuration() time.Duration {
	return durationValue(c.ScopeScanTimeout)
}
func (c GatewayConfig) ScopeRetryTTLDuration() time.Duration { return durationValue(c.ScopeRetryTTL) }
func (c GatewayConfig) IndexPollIntervalDuration() time.Duration {
	return durationValue(c.IndexPollInterval)
}

const (
	defaultGatewayTXTCacheTTL   = 300   // 5m
	defaultGatewayTXTStaleGrace = 86400 // 24h
	defaultGatewayRootMaxAge    = 60
	defaultGatewayContentScope  = "site"
	defaultGatewayHTTPSListen   = ":443"
	defaultGatewayHTTPListen    = ":80"
	defaultGatewayACMEDirectory = "https://acme-v02.api.letsencrypt.org/directory"
)

// validateNodeMode rejects anything but [node] mode's two recognised
// values (empty counts as "standard"). See NodeConfig.Mode's doc comment
// for why nothing else in this package, or in internal/gateway, branches
// on the value itself.
func validateNodeMode(mode string) error {
	switch mode {
	case "", "standard", "gateway":
		return nil
	default:
		return fmt.Errorf(`invalid [node] mode %q: must be "standard" or "gateway"`, mode)
	}
}

// finalizeGateway applies every gateway default and intrinsic validation:
// [node] mode, numeric/path defaults, strict content_scope checking, and
// api_host resolution. Load separately checks the external sites file; Parse
// deliberately performs no file reads. configPath is the config-file path used for
// SitesFile's "next to this node's own config file" default.
func finalizeGateway(cfg *Config, configPath string) error {
	if err := validateNodeMode(cfg.Node.Mode); err != nil {
		return err
	}
	if err := validateSettingsRestartHour(cfg.Node.SettingsRestartHour); err != nil {
		return err
	}

	if cfg.Gateway.TXTCacheTTL <= 0 {
		cfg.Gateway.TXTCacheTTL = defaultGatewayTXTCacheTTL
	}
	if cfg.Gateway.TXTStaleGrace <= 0 {
		cfg.Gateway.TXTStaleGrace = defaultGatewayTXTStaleGrace
	}
	if cfg.Gateway.RootMaxAge <= 0 {
		cfg.Gateway.RootMaxAge = defaultGatewayRootMaxAge
	}
	if cfg.Gateway.HTTPSListen == "" {
		cfg.Gateway.HTTPSListen = defaultGatewayHTTPSListen
	}
	if cfg.Gateway.HTTPListen == "" && cfg.Gateway.IPTLS != "acme" {
		cfg.Gateway.HTTPListen = defaultGatewayHTTPListen
	}
	if cfg.Gateway.ACMEDirectory == "" {
		cfg.Gateway.ACMEDirectory = defaultGatewayACMEDirectory
	}
	switch cfg.Gateway.ContentScope {
	case "":
		cfg.Gateway.ContentScope = defaultGatewayContentScope
	case "site", "any":
		// explicit and valid
	default:
		return fmt.Errorf(`invalid [gateway] content_scope %q: must be "" (defaults to "site"), "site" or "any"`, cfg.Gateway.ContentScope)
	}
	if err := validateGatewaySiteConfig(cfg.Gateway); err != nil {
		return err
	}
	if cfg.Gateway.SitesFile == "" {
		// "the config dir" is wherever this node's own config
		// file lives, whatever it's named — not a hardcoded path — so a
		// gateway's sites file always sits next to its anvil.toml.
		cfg.Gateway.SitesFile = filepath.Join(filepath.Dir(configPath), "gateway-sites.conf")
	}

	apiIPs, err := CanonicalGatewayAPIIPs(cfg.Gateway.APIIPs)
	if err != nil {
		return err
	}
	cfg.Gateway.APIIPs = apiIPs
	if err := validateGatewayIPTLS(cfg.Gateway); err != nil {
		return err
	}
	// api_host is resolved from, and reconciled against, [node]
	// public_url. With the gateway off, none of this can stop the node
	// from starting: a disagreeing api_host/public_url and an api_host
	// that happens to also be listed in the sites file are both only real
	// problems once the gateway is actually serving anything — the same
	// reasoning the missing-identity check below applies. An IP public_url
	// must be in api_ips and is routed through that list without an api_host.
	apiHost := strings.TrimSpace(cfg.Gateway.APIHost)
	publicURL := cfg.Node.PublicURL
	if cfg.Gateway.Enabled && len(apiIPs) != 0 {
		publicURL = normalizeGatewayBracketedIPURL(publicURL)
	}
	publicHost := urlHost(publicURL)
	if cfg.Gateway.Enabled {
		if ip, err := parseGatewayAPIHostIP(apiHost); err == nil && slices.Contains(apiIPs, ip.String()) {
			return fmt.Errorf("[gateway] api_host %q is also listed in gateway.api_ips; use api_ips for this address", apiHost)
		}
		isIP, err := validateGatewayPublicIPURL(publicURL, publicHost, apiIPs)
		if err != nil {
			return err
		}
		if isIP {
			if publicURL != cfg.Node.PublicURL {
				cfg.Node.PublicURL = strings.TrimSpace(publicURL)
			}
			publicHost = "" // An IP public URL is routed through APIIPs.
		}
	}
	switch {
	case apiHost == "":
		apiHost = publicHost
	case cfg.Gateway.Enabled && publicHost != "" && !strings.EqualFold(apiHost, publicHost):
		return fmt.Errorf("[gateway] api_host %q and [node] public_url's host %q disagree: overlay federation calls this node at public_url, so a mismatch would 404 it", apiHost, publicHost)
	}
	if cfg.Gateway.Enabled && apiHost == "" && len(apiIPs) == 0 {
		if strings.TrimSpace(cfg.Node.PublicURL) != "" {
			return fmt.Errorf("[node] public_url must have a host when used as the gateway's API identity")
		}
		return fmt.Errorf("[gateway] api_host or api_ips is required when [gateway] enabled is true and [node] public_url is empty")
	}
	cfg.Gateway.APIHost = apiHost

	return nil
}

func validateGatewaySiteConfig(cfg GatewayConfig) error {
	if cfg.SiteConfig != "on" && cfg.SiteConfig != "off" {
		return fmt.Errorf("gateway.site_config must be on or off")
	}
	if len(cfg.SiteConfigSites) > 64 {
		return fmt.Errorf("gateway.site_config_sites accepts at most 64 entries")
	}
	seen := make(map[string]bool, len(cfg.SiteConfigSites))
	for _, value := range cfg.SiteConfigSites {
		entry, err := sitesfile.ParseEntry(value)
		if err != nil || entry.Value != value || seen[value] {
			return fmt.Errorf("gateway.site_config_sites requires unique lower-case site entries")
		}
		seen[value] = true
	}
	return nil
}

func validateGatewaySitesOverlap(cfg *Config) error {
	if !cfg.Gateway.Enabled {
		return nil
	}
	if cfg.Gateway.APIHost != "" && sitesFileListsDomain(cfg.Gateway.SitesFile, cfg.Gateway.APIHost) {
		return fmt.Errorf("[gateway] api_host %q must not also be listed as a site in the sites file (%s): the API always wins, so a conflicting domain entry there is refused", cfg.Gateway.APIHost, cfg.Gateway.SitesFile)
	}
	return validateGatewaySiteIPs(cfg.Gateway.SitesFile, cfg.Gateway.APIIPs)
}

// urlHost extracts the hostname from a URL string such as
// "https://node.example.com", or "" if raw is empty or unparseable.
func urlHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

// sitesFileListsDomain reports whether path's sites file, if present and
// readable, lists domain (case-insensitively, ignoring one trailing dot —
// the same normalisation internal/gateway's own validateDomain and
// normalizeHost apply) as a "domain" entry. A missing or unreadable file
// reports false — this overlap check only refuses a config it can
// affirmatively see conflicts in; a malformed sites file is
// internal/gateway's own concern at runtime (Allowlist logs and keeps the
// last good snapshot). This package deliberately doesn't import
// internal/gateway for its full parser: the only thing Load needs here is
// this one literal-match check, not sites-file validation.
func sitesFileListsDomain(path, domain string) bool {
	want := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	return want != "" && matchingGatewaySiteDomain(path, func(got string) bool { return got == want }) != ""
}

func matchingGatewaySiteDomain(path string, matches func(string) bool) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.EqualFold(fields[0], "domain") {
			continue
		}
		got := strings.TrimSuffix(strings.ToLower(fields[1]), ".")
		if matches(got) {
			return got
		}
	}
	return ""
}
