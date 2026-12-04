package netguard

import (
	"testing"
)

// StubNetwork is the process-wide Network of a test: a stub resolver and a
// recording direct dialer, so a client built by PublicClient (the relay's, for
// one) runs the real Public transport and dial path against a local server.
type StubNetwork struct {
	direct *directRecorder
}

// InstallStubNetwork makes a stub Network the process-wide one for the test:
// hosts maps a name to the addresses the resolver answers, and routes maps an
// "address:port" the dial would connect to onto the real local listener. The
// previous Network returns when the test ends. Only external tests of this
// package (through this export_test.go) can call it.
func InstallStubNetwork(t *testing.T, hosts map[string][]string, routes map[string]string) *StubNetwork {
	t.Helper()
	resolver := newStubResolver()
	for host, list := range hosts {
		resolver.set(host, addrs(list...))
	}
	direct := &directRecorder{routes: routes}
	n := testNetwork(t, "", "off", resolver, direct)
	prior := current.Load()
	current.Store(n)
	t.Cleanup(func() { current.Store(prior) })
	return &StubNetwork{direct: direct}
}

// Dialed returns the addresses the direct dialer was asked to connect.
func (s *StubNetwork) Dialed() []string { return s.direct.seen() }
