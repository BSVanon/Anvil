package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
)

const noPublicGatewayIP = "no public address on this machine's interfaces (NAT?) — set ANVIL_API_IPS to the server's public IP(s)"

type gatewayIPReader func() ([]net.Addr, []byte, error)

func isGuidedGatewayIPAnswer(answer string) bool {
	if answer == "auto" {
		return true
	}
	for _, value := range strings.Split(answer, ",") {
		if _, err := netip.ParseAddr(strings.TrimSpace(value)); err != nil {
			return false
		}
	}
	return true
}

func readGatewayIPInterfaces() ([]net.Addr, []byte, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, nil, fmt.Errorf("read network interfaces: %w", err)
	}
	ipv6, err := os.ReadFile("/proc/net/if_inet6")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("read IPv6 interfaces: %w", err)
	}
	return addrs, ipv6, nil
}

func resolveDeployAPIIPs(raw string, read gatewayIPReader) ([]string, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "":
		return nil, nil
	case "auto":
		if read == nil {
			read = readGatewayIPInterfaces
		}
	default:
		return config.CanonicalGatewayAPIIPs(strings.Split(raw, ","))
	}
	addrs, ipv6, err := read()
	if err != nil {
		return nil, err
	}
	var public []string
	addPublicIP := func(ip netip.Addr) {
		if config.IsPublicGatewayIP(ip) && !slices.Contains(public, ip.String()) {
			public = append(public, ip.String())
		}
	}
	for _, addr := range addrs {
		if ip := gatewayInterfaceIP(addr); ip.Is4() {
			addPublicIP(ip)
		}
	}
	stable, err := stableGatewayIPv6(ipv6)
	if err != nil {
		return nil, err
	}
	for _, ip := range stable {
		addPublicIP(ip)
	}
	switch {
	case len(public) == 0:
		return nil, errors.New(noPublicGatewayIP)
	case len(public) > config.MaxGatewayAPIIPs:
		return nil, fmt.Errorf("found more than %d public addresses — set ANVIL_API_IPS to an explicit list", config.MaxGatewayAPIIPs)
	}
	return public, nil
}

func gatewayInterfaceIP(addr net.Addr) netip.Addr {
	if subnet, ok := addr.(*net.IPNet); ok {
		ip, _ := netip.AddrFromSlice(subnet.IP)
		_, bits := subnet.Mask.Size()
		if bits == 32 {
			return ip.Unmap()
		}
		return ip
	}
	literal, _, _ := strings.Cut(addr.String(), "/")
	ip, _ := netip.ParseAddr(literal)
	return ip.WithZone("")
}

func stableGatewayIPv6(data []byte) ([]netip.Addr, error) {
	const unstableFlags = 0x01 | 0x20 | 0x40 | 0x08 // temporary, deprecated, tentative, dadfailed
	var ips []netip.Addr
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 6 || len(fields[0]) != 32 {
			return nil, fmt.Errorf("invalid IPv6 interface record in /proc/net/if_inet6")
		}
		flags, err := strconv.ParseUint(fields[4], 16, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid IPv6 interface flags in /proc/net/if_inet6: %w", err)
		}
		if flags&unstableFlags != 0 {
			continue
		}
		var addr [16]byte
		if _, err := hex.Decode(addr[:], []byte(fields[0])); err != nil {
			return nil, fmt.Errorf("invalid IPv6 interface address in /proc/net/if_inet6: %w", err)
		}
		ips = append(ips, netip.AddrFrom16(addr))
	}
	return ips, nil
}

func gatewayIPAuthority(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]"
	}
	return ip
}
