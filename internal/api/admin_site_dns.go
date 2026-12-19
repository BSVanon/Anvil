package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const siteDNSLookupTimeout = 3 * time.Second

// SiteDNSLookup supplies the resolver used by the operator DNS view.
type SiteDNSLookup interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
	LookupTXT(context.Context, string) ([]string, error)
}

type siteDNSReport struct {
	Domain       string   `json:"domain"`
	A            []string `json:"a"`
	AAAA         []string `json:"aaaa"`
	TXT          []string `json:"txt"`
	SelfIPs      []string `json:"self_ips"`
	IncludesSelf bool     `json:"includes_self"`
	CheckedAt    string   `json:"checked_at"`
	Cached       bool     `json:"cached"`
	Error        string   `json:"error"`
}

func (s *Server) handleAdminSiteDNS(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("entry")
	ip, _ := netip.ParseAddr(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if ip.IsValid() {
		writeCodedError(w, http.StatusBadRequest, "site_not_domain", "Site entry must be a domain.")
		return
	}
	entry, err := sitesfile.ParseEntry(raw)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "site_invalid", "Site entry is invalid.")
		return
	}
	if entry.Kind != "domain" {
		writeCodedError(w, http.StatusBadRequest, "site_not_domain", "Site entry must be a domain.")
		return
	}
	for _, source := range s.adminSiteFiles() {
		if source.path == "" {
			continue
		}
		entries, err := sitesfile.Read(source.path)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "sites unavailable")
			return
		}
		if containsSite(entries, entry) {
			result := s.admin.siteDNS.report(r.Context(), entry.Value, s.gatewayAPIIPs, r.URL.Query().Get("fresh") == "1")
			writeJSON(w, http.StatusOK, result)
			return
		}
	}
	writeCodedError(w, http.StatusNotFound, "site_unknown", "Site is not configured.")
}

func (c *siteDNSCache) resolve(ctx context.Context, domain string, apiIPs gateway.APIIPSet) siteDNSReport {
	result := emptySiteDNSReport(domain)

	// Use absolute DNS names so the resolver's search suffixes cannot
	// substitute a different domain for the configured entry.
	ipCtx, cancelIP := context.WithTimeout(ctx, siteDNSLookupTimeout)
	addrs, ipErr := c.lookup.LookupIPAddr(ipCtx, domain+".")
	cancelIP()
	if errors.Is(ipErr, netguard.ErrLocalDNSOff) {
		result.Error = "proxy_all"
		return result
	}
	txtCtx, cancelTXT := context.WithTimeout(ctx, siteDNSLookupTimeout)
	txt, txtErr := c.lookup.LookupTXT(txtCtx, "_ordfs."+domain+".")
	cancelTXT()
	if errors.Is(txtErr, netguard.ErrLocalDNSOff) {
		result.Error = "proxy_all"
		return result
	}

	self := c.selfIPs(apiIPs)
	for ip := range self {
		result.SelfIPs = append(result.SelfIPs, ip.String())
	}
	slices.Sort(result.SelfIPs)
	for _, addr := range addrs {
		ip, ok := netip.AddrFromSlice(addr.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if ip.Is4() {
			result.A = append(result.A, ip.String())
		} else {
			result.AAAA = append(result.AAAA, ip.String())
		}
		_, matches := self[ip]
		result.IncludesSelf = result.IncludesSelf || matches
	}
	result.TXT = append(result.TXT, txt...)
	result.setLookupError(ipErr)
	if result.Error == "" {
		result.setLookupError(txtErr)
	}
	return result
}

func emptySiteDNSReport(domain string) siteDNSReport {
	return siteDNSReport{Domain: domain, A: []string{}, AAAA: []string{}, TXT: []string{}, SelfIPs: []string{}}
}

func (c *siteDNSCache) selfIPs(apiIPs gateway.APIIPSet) map[netip.Addr]struct{} {
	self := make(map[netip.Addr]struct{}, len(apiIPs))
	for ip := range apiIPs {
		self[ip.Unmap()] = struct{}{}
	}
	addrs, _ := c.interfaceAddrs()
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr().Unmap()
		if ip.IsGlobalUnicast() && !ip.IsPrivate() {
			self[ip] = struct{}{}
		}
	}
	return self
}

func (r *siteDNSReport) setLookupError(err error) {
	if err == nil {
		return
	}
	r.Error = "other"
	var dns *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		r.Error = "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		r.Error = "refused"
	case errors.As(err, &dns):
		switch {
		case dns.IsNotFound:
			r.Error = "nxdomain"
		case dns.Err == "connection refused", dns.Err == "refused", strings.HasSuffix(dns.Err, ": connection refused"):
			r.Error = "refused"
		case dns.Err == "server failure", dns.Err == "server misbehaving" && dns.IsTemporary:
			r.Error = "servfail"
		}
	}
}
