// Package logaddr is the one place a client address may be turned into a log
// value. The setting log.client_addresses picks what a log line carries:
//
//	off    (default) no address at all: the attribute is left out
//	prefix IPv4 /24 or IPv6 /48, enough to tell networks apart
//	full   the address as the node saw it
//
// Code that logs a client address must route it through Args or Value. A
// guard test (guard_test.go) fails when a RemoteAddr, X-Forwarded-For,
// X-Real-IP or Forwarded value reaches a log call any other way. Messaging,
// queue, feed, claim, push, relay and OHTTP code never logs a client address
// or destination at all, whatever the setting; see docs/LOGGING_POLICY.md.
package logaddr

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
)

// Mode is how much of a client address a log line may carry.
type Mode int32

const (
	// Off is the zero value and the default: nothing is logged.
	Off Mode = iota
	Prefix
	Full
)

var mode atomic.Int32 // zero value = Off, the safe default

// String is the setting value for m.
func (m Mode) String() string {
	switch m {
	case Prefix:
		return "prefix"
	case Full:
		return "full"
	}
	return "off"
}

// Parse reads a log.client_addresses value. Empty means off.
func Parse(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "off":
		return Off, nil
	case "prefix":
		return Prefix, nil
	case "full":
		return Full, nil
	}
	return Off, fmt.Errorf("log.client_addresses must be off, prefix or full, got %q", s)
}

// SetMode installs the process-wide mode.
func SetMode(m Mode) { mode.Store(int32(m)) }

// Current is the process-wide mode.
func Current() Mode { return Mode(mode.Load()) }

// Value is addr as the current mode lets a log line carry it, or "" when
// nothing may be logged. addr may be host:port, a bare IP or a bracketed IPv6.
func Value(addr string) string { return Format(Current(), addr) }

// URLHost applies Value to the host and optional port of an HTTP or WebSocket URL.
func URLHost(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
		return Value(u.Host)
	default:
		return ""
	}
}

// Args is the slog key/value pair for addr under key, or nil when the mode
// logs no address, so a caller appends it: args = append(args, logaddr.Args(k, a)...).
func Args(key, addr string) []any {
	v := Value(addr)
	if v == "" {
		return nil
	}
	return []any{key, v}
}

// Format is Value for an explicit mode. An address that does not parse as an
// IP is dropped in prefix mode rather than logged whole.
func Format(m Mode, addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" || m == Off {
		return ""
	}
	if m == Full {
		return addr
	}
	if strings.Contains(addr, ",") { // an X-Forwarded-For list: truncate each entry
		var out []string
		for _, part := range strings.Split(addr, ",") {
			if v := Format(m, part); v != "" {
				out = append(out, v)
			}
		}
		return strings.Join(out, ", ")
	}
	ip, ok := parseIP(addr)
	if !ok {
		return ""
	}
	bits := 24
	if !ip.Is4() {
		bits = 48
	}
	p, err := ip.Prefix(bits)
	if err != nil {
		return ""
	}
	return p.String()
}

func parseIP(addr string) (netip.Addr, bool) {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		addr = h
	}
	addr = strings.Trim(addr, "[]")
	if i := strings.IndexByte(addr, '%'); i >= 0 { // IPv6 zone
		addr = addr[:i]
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}
