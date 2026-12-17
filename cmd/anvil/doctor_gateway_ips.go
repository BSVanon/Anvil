package main

import (
	"net"
	"net/netip"

	"github.com/BSVanon/Anvil/internal/config"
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
