package main

import (
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

func readGatewayInterfaceIPs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	ips := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		ips = append(ips, gatewayInterfaceIP(addr))
	}
	return ips, nil
}

func doctorGatewayIPs(values []string, read func() ([]net.Addr, error)) int {
	if len(values) == 0 {
		return 0
	}
	addrs, err := read()
	if err != nil {
		warn("gateway.api_ips: could not read network interfaces: %v", err)
	}
	local := make(map[netip.Addr]bool, len(addrs))
	for _, addr := range addrs {
		local[gatewayInterfaceIP(addr)] = true
	}
	issues := 0
	for _, value := range values {
		ip, _ := netip.ParseAddr(value)
		switch {
		case !config.IsPublicGatewayIP(ip):
			fail("gateway.api_ips %s is not a public IP", value)
			issues++
		case local[ip]:
			pass("gateway.api_ips %s is on a local interface", value)
		case err == nil:
			warn("gateway.api_ips %s is not on any local interface (expected with 1:1 NAT)", value)
		default:
			warn("gateway.api_ips %s could not be checked against local interfaces", value)
		}
	}
	return issues
}

func doctorGatewayIPCerts(cfg *config.Config, now time.Time) int {
	if cfg.Gateway.IPTLS != "acme" {
		return 0
	}
	issues := 0
	if !cfg.Gateway.AcceptTOS {
		fail("gateway.ip_cert: gateway.acme_accept_tos is false")
		issues++
	}
	for _, cert := range gateway.ReadIPCertStatus(cfg.Node.DataDir, cfg.Gateway.APIIPs) {
		detail := "certificate missing or unreadable"
		if !cert.NotAfter.IsZero() {
			detail = "certificate expires " + cert.NotAfter.UTC().Format(time.RFC3339)
		}
		if !cert.NotAfter.IsZero() && !now.Before(cert.NotAfter) {
			detail = "certificate expired " + cert.NotAfter.UTC().Format(time.RFC3339)
		} else if now.Before(cert.NotBefore) {
			detail = "certificate is not valid until " + cert.NotBefore.UTC().Format(time.RFC3339)
		}
		if cert.LastError != "" {
			detail += fmt.Sprintf(", last renewal error %q", cert.LastError)
		}
		switch doctor.IPCertificateStatus(cert, now) {
		case doctor.StatusFail:
			fail("gateway.ip_cert %s: %s", cert.IP, detail)
			issues++
		case doctor.StatusWarn:
			warn("gateway.ip_cert %s: %s", cert.IP, detail)
		case doctor.StatusOK:
			pass("gateway.ip_cert %s: %s", cert.IP, detail)
		}
	}
	return issues
}
