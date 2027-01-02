package handles

import (
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// SelectMessageBoxHost returns the first qualifying public host in index order.
func SelectMessageBoxHost(hosts []string) (string, bool) {
	for _, raw := range hosts {
		if len(raw) > 512 || strings.ContainsAny(raw, "%?#") {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || netguard.CheckPublicURL(u) != nil {
			continue
		}
		if host, ok := messaging.NormaliseHost(raw); ok {
			return host, true
		}
	}
	return "", false
}
