package netguard

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"
)

// socksRequest is one CONNECT a fakeSOCKS5 received: the address type
// (1 IPv4, 3 domain name, 4 IPv6) and the host and port as sent.
type socksRequest struct {
	atyp byte
	host string
	port int
}

func (r socksRequest) target() string { return net.JoinHostPort(r.host, strconv.Itoa(r.port)) }

// fakeSOCKS5 is a minimal RFC 1928 server for tests: no authentication,
// CONNECT only. It records each request and connects a target found in
// routes ("host:port" as sent -> real address) by piping bytes; any other
// target gets reply 4 (host unreachable).
type fakeSOCKS5 struct {
	t      *testing.T
	ln     net.Listener
	routes map[string]string

	mu       sync.Mutex
	requests []socksRequest
}

func newFakeSOCKS5(t *testing.T, routes map[string]string) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSOCKS5{t: t, ln: ln, routes: routes}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

func (f *fakeSOCKS5) url() string { return "socks5h://" + f.ln.Addr().String() }

func (f *fakeSOCKS5) seen() []socksRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]socksRequest(nil), f.requests...)
}

func (f *fakeSOCKS5) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeSOCKS5) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 {
		return
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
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
	r := socksRequest{atyp: req[3], host: host, port: int(binary.BigEndian.Uint16(portBytes))}
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	backend, ok := f.routes[r.target()]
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

// deadProxyURL is a socks5h URL whose port nothing listens on.
func deadProxyURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "socks5h://" + addr
}

// directRecorder replaces a Network's direct dials: it records each
// address dialed and connects it to routes[address], or fails. An address
// in hang is a black hole: its dial waits until ctx ends, then fails with
// an error that names the address, as a real dial's does.
type directRecorder struct {
	mu     sync.Mutex
	dialed []string
	routes map[string]string
	hang   map[string]bool
}

type stringAddr string

func (a stringAddr) Network() string { return "tcp" }
func (a stringAddr) String() string  { return string(a) }

func (d *directRecorder) hook(_ Kind, timeout time.Duration) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		d.mu.Lock()
		d.dialed = append(d.dialed, address)
		backend, ok := d.routes[address]
		hang := d.hang[address]
		d.mu.Unlock()
		if hang {
			<-ctx.Done()
			return nil, &net.OpError{Op: "dial", Net: network, Addr: stringAddr(address), Err: ctx.Err()}
		}
		if !ok {
			return nil, &net.OpError{Op: "dial", Net: network, Err: io.ErrUnexpectedEOF}
		}
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", backend)
	}
}

func (d *directRecorder) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.dialed...)
}

// stubResolver answers each lookup of a host from a list of answers, one
// per call; the last answer repeats. It counts calls.
type stubResolver struct {
	mu      sync.Mutex
	answers map[string][][]netip.Addr
	calls   map[string]int
}

func newStubResolver() *stubResolver {
	return &stubResolver{answers: map[string][][]netip.Addr{}, calls: map[string]int{}}
}

func (r *stubResolver) set(host string, answers ...[]netip.Addr) { r.answers[host] = answers }

func (r *stubResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.calls[host]
	r.calls[host] = i + 1
	answers := r.answers[host]
	if len(answers) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if i >= len(answers) {
		i = len(answers) - 1
	}
	return answers[i], nil
}

func (r *stubResolver) count(host string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[host]
}

func (r *stubResolver) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		n += c
	}
	return n
}

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

// testNetwork builds a Network for the settings with a stub resolver and a
// recording direct dialer.
func testNetwork(t *testing.T, proxyURL, mode string, resolver *stubResolver, direct *directRecorder) *Network {
	t.Helper()
	n, err := New(proxyURL, mode)
	if err != nil {
		t.Fatalf("New(%q, %q): %v", proxyURL, mode, err)
	}
	n.resolver = resolver
	n.direct = direct.hook
	return n
}
