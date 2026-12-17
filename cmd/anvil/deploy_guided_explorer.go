package main

import (
	"net"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
)

// guidedExplorerURL is the explorer address to print. A gateway serves its API
// host over TLS on the gateway HTTPS port; a node with an API certificate
// serves TLS on the API port. Otherwise the explorer is plain http.
func guidedExplorerURL(cfg *config.Config, host, apiPort string) string {
	switch {
	case cfg.Gateway.Enabled:
		if port, err := listenPort(cfg.Gateway.HTTPSListen); err == nil && port != "" && port != "443" {
			return "https://" + net.JoinHostPort(host, port) + "/explorer"
		}
		return "https://" + gatewayIPAuthority(host) + "/explorer"
	case cfg.API.TLSCert != "" && cfg.API.TLSKey != "":
		return "https://" + net.JoinHostPort(host, apiPort) + "/explorer"
	}
	return "http://" + net.JoinHostPort(host, apiPort) + "/explorer"
}

func resolveExplorerHost(gatewayAPIHost, publicURL string, addrs []net.Addr) string {
	if host := hostOnly(gatewayAPIHost); host != "" {
		return host
	}
	if parsed, err := url.Parse(publicURL); err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err == nil && ip.IsGlobalUnicast() {
			return ip.String()
		}
	}
	return "<your-ip>"
}

func hostOnly(value string) string {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "://") {
		if parsed, err := url.Parse(value); err == nil {
			return parsed.Hostname()
		}
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		return host
	}
	if net.ParseIP(strings.Trim(value, "[]")) != nil {
		return strings.Trim(value, "[]")
	}
	return value
}
