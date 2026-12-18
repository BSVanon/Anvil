package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const MaxGatewayAPIIPs = 4

var gatewayCGNAT = netip.MustParsePrefix("100.64.0.0/10")

const defaultGatewayIPACMEProfile = "shortlived"

var gatewayIPACMEProfilePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

func validateGatewayIPTLS(cfg GatewayConfig) error {
	switch cfg.IPTLS {
	case "":
	case "acme":
		if !cfg.Enabled || len(cfg.APIIPs) == 0 || strings.TrimSpace(cfg.HTTPListen) == "" {
			return fmt.Errorf("gateway.ip_tls acme requires gateway.enabled, gateway.api_ips and gateway.http_listen")
		}
	default:
		return fmt.Errorf(`gateway.ip_tls must be "" or "acme"`)
	}
	directory, err := url.Parse(cfg.IPACMEDirectory)
	if err != nil || directory.Scheme != "https" || directory.Hostname() == "" || directory.User != nil || directory.Fragment != "" {
		return fmt.Errorf("gateway.ip_acme_directory must be an https URL without user information or a fragment")
	}
	if !gatewayIPACMEProfilePattern.MatchString(cfg.IPACMEProfile) {
		return fmt.Errorf("gateway.ip_acme_profile must contain only lowercase letters, digits, underscores or hyphens")
	}
	return nil
}

func parseGatewayAPIHostIP(host string) (netip.Addr, error) {
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		host = hostname
	}
	return parseGatewayIPHost(host)
}

// IsPublicGatewayIP reports whether an address is eligible for gateway.api_ips.
func IsPublicGatewayIP(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && ip.Zone() == "" && !ip.IsPrivate() &&
		!ip.Is4In6() && !gatewayCGNAT.Contains(ip)
}

// CanonicalGatewayAPIIPs validates the configured list and preserves its order.
func CanonicalGatewayAPIIPs(values []string) ([]string, error) {
	if len(values) > MaxGatewayAPIIPs {
		return nil, fmt.Errorf("gateway.api_ips accepts at most %d entries", MaxGatewayAPIIPs)
	}
	if len(values) == 0 {
		return values, nil
	}
	canonical := make([]string, 0, len(values))
	for _, value := range values {
		ip, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil || !IsPublicGatewayIP(ip) {
			return nil, fmt.Errorf("gateway.api_ips entry %q must be a public IP literal", value)
		}
		value = ip.String()
		if slices.Contains(canonical, value) {
			return nil, fmt.Errorf("gateway.api_ips has duplicate entry %q", value)
		}
		canonical = append(canonical, value)
	}
	return canonical, nil
}

func parseGatewayIPHost(host string) (netip.Addr, error) {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return netip.ParseAddr(strings.TrimSuffix(strings.ToLower(host), "."))
}

// normalizeGatewayBracketedIPURL removes a trailing dot inside IPv6 brackets
// so net/url can extract the host for gateway validation.
func normalizeGatewayBracketedIPURL(raw string) string {
	scheme, remainder, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	end := strings.IndexAny(remainder, "/?#")
	if end < 0 {
		end = len(remainder)
	}
	authority := remainder[:end]
	start := strings.LastIndexByte(authority, '@') + 1
	if !strings.HasPrefix(authority[start:], "[") {
		return raw
	}
	host, suffix, ok := strings.Cut(authority[start+1:], "]")
	if ip, err := parseGatewayIPHost(host); !ok || !strings.HasSuffix(host, ".") || err != nil || !ip.Is6() {
		return raw
	}
	return scheme + "://" + authority[:start+1] + strings.TrimSuffix(host, ".") + "]" + suffix + remainder[end:]
}

func validateGatewayPublicIPURL(raw, host string, apiIPs []string) (bool, error) {
	// Without api_ips, a gateway's public_url keeps the earlier rules: an IP
	// host still becomes api_host, so configs that loaded before api_ips
	// existed keep loading.
	if len(apiIPs) == 0 {
		return false, nil
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("[node] public_url is invalid for the gateway: %w", err)
	}
	// URL.Hostname treats the last colon of a bare IPv6 authority as
	// a port separator. Such an authority needs brackets.
	if bare, err := parseGatewayIPHost(u.Host); err == nil && bare.Is6() && !strings.HasPrefix(u.Host, "[") {
		return false, fmt.Errorf("[node] public_url must bracket an IPv6 gateway IP")
	}
	ip, err := parseGatewayIPHost(host)
	if err != nil {
		return false, nil
	}
	if u.Scheme != "https" {
		return false, fmt.Errorf("[node] public_url must use https for a gateway IP")
	}
	if !slices.Contains(apiIPs, ip.String()) {
		return false, fmt.Errorf("[node] public_url IP %q must be listed in gateway.api_ips", ip)
	}
	return true, nil
}

func validateGatewaySiteIPs(path string, apiIPs []string) error {
	if len(apiIPs) == 0 {
		return nil
	}
	conflict := matchingGatewaySiteDomain(path, func(domain string) bool {
		ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(domain, "["), "]"))
		return err == nil && slices.Contains(apiIPs, ip.String())
	})
	if conflict != "" {
		return fmt.Errorf("gateway.api_ips entry %q must not also be listed as a site in the sites file (%s)", conflict, path)
	}
	return nil
}
