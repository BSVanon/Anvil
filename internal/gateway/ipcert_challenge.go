package gateway

import (
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

const ipChallengePrefix = "/.well-known/acme-challenge/"

type ipCertChallenges struct {
	mu      sync.RWMutex
	pending map[netip.Addr]map[string]string
}

func (c *ipCertChallenges) hold(ip netip.Addr, token, response string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[ip] == nil {
		c.pending[ip] = make(map[string]string)
	}
	c.pending[ip][token] = response
}

func (c *ipCertChallenges) clear(ip netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, ip)
}

func (c *ipCertChallenges) handler(ips APIIPSet, fallback http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, match := strings.CutPrefix(r.URL.Path, ipChallengePrefix)
		ip := ips.match(normalizeHost(r.Host))
		if !match || !ip.IsValid() {
			fallback.ServeHTTP(w, r)
			return
		}
		c.mu.RLock()
		response, pending := c.pending[ip][token]
		c.mu.RUnlock()
		if !pending || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			fallback.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, response)
		}
	})
}
