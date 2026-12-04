// Package relay is the owner relay: it posts one body to a public queue on
// another host for an identity homed on this node. The caller's address never
// reaches the destination, and the destination never reaches a log or an
// error text. Every call goes through netguard's public client.
package relay

import (
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// ErrDestination is the one refusal for a destination that is not
// https://<public host>[:port]/q/<id>. It names nothing about the cause.
var ErrDestination = errors.New("relay: destination refused")

const queuePathPrefix = "/q/"

// ParseDestination checks raw against the exact shape
// https://<host>[:port]/q/<id>: https, no userinfo, query or fragment,
// nothing else in the path, <id> in the queue ID format (lowercase hex, 32
// characters), and a host the public address guard accepts (no private,
// loopback or link-local literal, no localhost). A host name is resolved at
// the dial, where every address is checked again.
func ParseDestination(raw string) (*url.URL, error) {
	const scheme = "https://"
	if !strings.HasPrefix(raw, scheme) || len(raw) > 512 {
		return nil, ErrDestination
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || strings.IndexByte(`\?#@%`, c) >= 0 {
			return nil, ErrDestination
		}
	}
	rest := raw[len(scheme):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return nil, ErrDestination
	}
	hostPort, path := rest[:slash], rest[slash:]
	if !strings.HasPrefix(path, queuePathPrefix) || !validQueueID(path[len(queuePathPrefix):]) {
		return nil, ErrDestination
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host != hostPort || u.Path != path || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, ErrDestination
	}
	if port := u.Port(); port != "" {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n < 1 || n > 65535 {
			return nil, ErrDestination
		}
	}
	if netguard.CheckPublicURL(u) != nil {
		return nil, ErrDestination
	}
	return u, nil
}

// validQueueID reports whether id has the queue ID format: lowercase hex of
// capbox.IDBytes bytes.
func validQueueID(id string) bool {
	if len(id) != 2*capbox.IDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
