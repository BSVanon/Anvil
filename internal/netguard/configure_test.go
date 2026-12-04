package netguard

import (
	"context"
	"errors"
	"testing"
	"time"
)

// resetProcessNetwork returns the process-wide Network to its start-up
// state for a test, and again when the test ends.
func resetProcessNetwork(t *testing.T) {
	t.Helper()
	reset := func() {
		configMu.Lock()
		current.Store(nil)
		dialedOnProcessNet.Store(false)
		configMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// TestConfigureRefusesAChangeAfterTheFirstDial: Configure before any dial
// sets the Network; after a dial on the process-wide Network it accepts the
// same settings and refuses different ones, so no connection made under the
// old settings outlives a change.
func TestConfigureRefusesAChangeAfterTheFirstDial(t *testing.T) {
	resetProcessNetwork(t)
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatal(err)
	}
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatalf("Configure before any dial refused: %v", err)
	}
	_, _ = TrustedDialer(Options{DialTimeout: time.Second}).DialContext(context.Background(), "tcp", "host.example.com:80")
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatalf("the same settings after a dial refused: %v", err)
	}
	if err := Configure("", "off"); !errors.Is(err, ErrConfiguredAfterDial) {
		t.Fatalf("a change after a dial = %v, want ErrConfiguredAfterDial", err)
	}
	if Default().Settings().Mode != "all" {
		t.Fatal("a refused Configure replaced the Network")
	}
}

// TestDialOnAnExplicitNetworkDoesNotLockConfigure: only the process-wide
// Network counts. A Dialer on a Network the caller built does not.
func TestDialOnAnExplicitNetworkDoesNotLockConfigure(t *testing.T) {
	resetProcessNetwork(t)
	n, err := New("", "off")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = n.Dialer(Trusted, Options{DialTimeout: time.Second}).DialContext(context.Background(), "tcp", "127.0.0.1:1")
	socks := newFakeSOCKS5(t, nil)
	if err := Configure(socks.url(), "all"); err != nil {
		t.Fatalf("Configure after a private Network's dial: %v", err)
	}
}
