package netguard

import (
	"net/http"
	"sync/atomic"
)

// A test of a package that makes outbound calls usually answers them with a
// stub instead of a server. SetRoundTripperForTest routes every request of a
// Trusted, Public or Loopback client built by this package to that stub for the
// life of the test, in place of the old habit of replacing
// http.DefaultTransport (which no node client uses now). It never changes
// what a dial does, and the call-graph guard refuses it in non-test code.
var testRoundTripper atomic.Pointer[http.RoundTripper]

// SetRoundTripperForTest installs rt for the test and restores the previous
// stub, if any, when it ends.
func SetRoundTripperForTest(tb interface {
	Helper()
	Cleanup(func())
}, rt http.RoundTripper) {
	tb.Helper()
	prior := testRoundTripper.Load()
	testRoundTripper.Store(&rt)
	tb.Cleanup(func() { testRoundTripper.Store(prior) })
}

// overridable is the Transport of a Trusted or Loopback client: the real
// transport, unless a test installed a stub.
type overridable struct{ base http.RoundTripper }

func (o overridable) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt := testRoundTripper.Load(); rt != nil {
		return (*rt).RoundTrip(req)
	}
	return o.base.RoundTrip(req)
}

// CloseIdleConnections passes through to the real transport.
func (o overridable) CloseIdleConnections() {
	if c, ok := o.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// ResetForTest clears the process-wide Network and the first-dial mark, so a
// test can call Configure again, and restores that state when the test ends.
// Tests of other packages use it (through nettest) to run a family's real
// outbound path under a fake proxy. It has no use outside tests.
func ResetForTest(tb interface {
	Helper()
	Cleanup(func())
}) {
	tb.Helper()
	reset := func() {
		configMu.Lock()
		current.Store(nil)
		dialedOnProcessNet.Store(false)
		configMu.Unlock()
	}
	reset()
	tb.Cleanup(reset)
}

// ResetOperatorHostsForTest clears the operator's host list and the origins
// that peers announced, so a test can set them, and restores the previous
// state when the test ends. It has no use outside tests.
func ResetOperatorHostsForTest(tb interface {
	Helper()
	Cleanup(func())
}) {
	tb.Helper()
	prior := operatorHosts.Load()
	announced.Lock()
	priorAnnounced := announced.bySource
	announced.bySource = nil
	announced.Unlock()
	operatorHosts.Store(nil)
	tb.Cleanup(func() {
		operatorHosts.Store(prior)
		announced.Lock()
		announced.bySource = priorAnnounced
		announced.Unlock()
	})
}
