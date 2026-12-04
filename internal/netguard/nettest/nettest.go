// Package nettest is a fake SOCKS5 proxy and an all-mode switch for tests
// that prove a package's outbound traffic goes through netguard: with
// net.proxy_mode all configured, the package's connection must arrive at the
// proxy (as a hostname, never resolved locally) or not at all.
package nettest

import (
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// Proxy is a minimal RFC 1928 server: no authentication, CONNECT only. It
// records every CONNECT target as sent, and pipes a target found in routes
// ("host:port" as sent -> real address); any other target is refused.
type Proxy struct {
	ln     net.Listener
	routes map[string]string
	mu     sync.Mutex
	seen   []string
}

// UseAllMode starts a Proxy, resets and configures netguard to net.proxy_mode
// all through it, and restores the process network when the test ends.
func UseAllMode(t *testing.T, routes map[string]string) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{ln: ln, routes: routes}
	t.Cleanup(func() { _ = ln.Close() })
	go p.serve()
	netguard.ResetForTest(t)
	if err := netguard.Configure("socks5h://"+ln.Addr().String(), "all"); err != nil {
		t.Fatal(err)
	}
	return p
}

// Seen returns the CONNECT targets the proxy received, as sent.
func (p *Proxy) Seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// Saw reports whether the proxy received a CONNECT to target.
func (p *Proxy) Saw(target string) bool {
	for _, s := range p.Seen() {
		if s == target {
			return true
		}
	}
	return false
}

// Await waits up to two seconds for the proxy to receive target.
func (p *Proxy) Await(target string) bool {
	for i := 0; i < 80; i++ {
		if p.Saw(target) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func (p *Proxy) serve() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(conn)
	}
}

func (p *Proxy) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, head[1])); err != nil {
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[0] != 5 || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		size := 4
		if req[3] == 4 {
			size = 16
		}
		raw := make([]byte, size)
		if _, err := io.ReadFull(conn, raw); err != nil {
			return
		}
		addr, _ := netip.AddrFromSlice(raw)
		host = addr.String()
	case 3:
		n := make([]byte, 1)
		if _, err := io.ReadFull(conn, n); err != nil {
			return
		}
		name := make([]byte, n[0])
		if _, err := io.ReadFull(conn, name); err != nil {
			return
		}
		host = string(name)
	default:
		return
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBytes); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes))))
	p.mu.Lock()
	p.seen = append(p.seen, target)
	p.mu.Unlock()
	backend, ok := p.routes[target]
	if !ok {
		_, _ = conn.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	up, err := net.DialTimeout("tcp", backend, 5*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
	<-done
}

// ProveHTTP runs one family's real outbound HTTP path under all mode. It
// starts a plain HTTP backend, routes "<family>.proxytest:80" to it through
// the proxy, calls get with that URL, and fails unless the proxy received a
// CONNECT for the hostname (sent as a name: socks5h, no local lookup).
func ProveHTTP(t *testing.T, family string, get func(rawURL string)) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(backend.Close)
	target := family + ".proxytest:80"
	proxy := UseAllMode(t, map[string]string{target: backend.Listener.Addr().String()})
	get("http://" + target + "/")
	if !proxy.Await(target) {
		t.Fatalf("%s: the proxy never received a CONNECT for %s (saw %v): the family's traffic bypasses it", family, target, proxy.Seen())
	}
}
