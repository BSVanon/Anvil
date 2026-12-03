// Package proxyconf parses the [net] proxy settings. It is a leaf package,
// shared by internal/config, which validates the settings at load, and
// internal/netguard, which applies them to every outbound connection, so
// both read the same rules.
//
// The model is Bitcoin Core's -proxy and -onlynet: one SOCKS5 proxy, and a
// mode that says which destinations use it.
package proxyconf

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Mode says which outbound connections go through the proxy.
type Mode string

const (
	// Off sends nothing through the proxy. A .onion host cannot be reached.
	Off Mode = "off"
	// Onion sends .onion hosts through the proxy and everything else direct.
	Onion Mode = "onion"
	// All sends every connection through the proxy. Nothing goes direct, so
	// a proxy that is down fails every dial.
	All Mode = "all"
)

// Scheme is the only proxy URL scheme accepted. socks5h resolves names at
// the proxy, so no destination name is looked up locally.
const Scheme = "socks5h"

// Settings is a validated [net] section.
type Settings struct {
	// Proxy is the SOCKS5 proxy's host:port, or empty for none.
	Proxy string
	Mode  Mode
}

// ParseMode returns the mode named by raw. An empty value is Off.
func ParseMode(raw string) (Mode, error) {
	switch Mode(strings.TrimSpace(raw)) {
	case "", Off:
		return Off, nil
	case Onion:
		return Onion, nil
	case All:
		return All, nil
	}
	return "", fmt.Errorf(`net.proxy_mode %q: must be "off", "onion" or "all"`, raw)
}

// ParseProxy returns the host:port of a socks5h://host:port URL. An empty
// value is no proxy. A user or password, a path other than "/", a query or
// a fragment is refused: the value is not a secret setting, and nothing
// else in it would be used.
func ParseProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("net.proxy: not a URL; want socks5h://host:port")
	}
	if u.Scheme != Scheme {
		if u.Scheme == "socks5" {
			return "", errors.New("net.proxy: socks5:// would resolve names locally; use socks5h://host:port")
		}
		return "", errors.New("net.proxy: want socks5h://host:port")
	}
	if u.User != nil {
		return "", errors.New("net.proxy: a user or password is not accepted")
	}
	if u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("net.proxy: want socks5h://host:port with nothing after the port")
	}
	host, port := u.Hostname(), u.Port()
	if host == "" {
		return "", errors.New("net.proxy: the host is missing")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("net.proxy: the port is missing or out of range")
	}
	return net.JoinHostPort(host, port), nil
}

// Parse validates a [net] section. Mode all needs a proxy: with none, no
// connection could be made, so it is refused here rather than left to fail
// every dial.
func Parse(proxy, mode string) (Settings, error) {
	m, err := ParseMode(mode)
	if err != nil {
		return Settings{}, err
	}
	addr, err := ParseProxy(proxy)
	if err != nil {
		return Settings{}, err
	}
	if m == All && addr == "" {
		return Settings{}, errors.New(`net.proxy_mode "all" needs net.proxy`)
	}
	return Settings{Proxy: addr, Mode: m}, nil
}
