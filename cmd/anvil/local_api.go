package main

import (
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// localAPIOrigin is where the operator CLIs reach the node's own API for a
// node.api_listen value. A wildcard or empty host is this host's loopback
// address; a host the node was bound to specifically is that host, so a node
// bound to one address is still reachable. A value that does not split into
// host and port keeps the loopback origin built from its last colon part.
func localAPIOrigin(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://127.0.0.1" + normalizePort(listen)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// operatorClientFor returns the client for a request that carries the
// operator token to origin: the loopback client for a loopback host, and one
// that dials loopback, private and link-local addresses only for any other
// bound host. Either way the peer is checked before the first byte.
func operatorClientFor(origin string, timeout time.Duration) *http.Client {
	if parsed, err := url.Parse(origin); err == nil && !netguard.IsLoopbackHost(parsed.Hostname()) {
		return operatorLocalHTTP(timeout)
	}
	return operatorLoopbackHTTP(timeout)
}

// operatorLocalHTTP is the client for a node bound to one loopback, private
// or link-local address: any other address is refused at the dial, and the
// peer is checked before the first byte.
func operatorLocalHTTP(timeout time.Duration) *http.Client {
	transport := netguard.LocalTransportVerified(netguard.TimeoutOptions(timeout), verifyNodeListener)
	return &http.Client{Transport: transport, Timeout: timeout}
}
