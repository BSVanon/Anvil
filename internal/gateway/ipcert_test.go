package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func startFakeIPManager(t *testing.T, m *IPCertManager) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)
	return cancel
}

func TestIPCertBootRenewalAndDisk(t *testing.T) {
	clock := newFakeIPClock()
	cfg := IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV6.String()}, AcceptTOS: true, Email: "operator@example.org"}
	fake := &fakeIPACME{clock: clock, wantEmail: cfg.Email}
	m := fakeIPManager(t, cfg, fake)
	cancel := startFakeIPManager(t, m)
	due := awaitIPTest(t, clock.waits)
	first := m.ipCertificate(ipCertTestV6)
	if first == nil || fake.orders.Load() != 1 || fake.registrations.Load() != 1 {
		t.Fatalf("boot issue: cert present = %v, orders = %d, registrations = %d", first != nil, fake.orders.Load(), fake.registrations.Load())
	}

	midpoint := first.Leaf.NotBefore.Add(first.Leaf.NotAfter.Sub(first.Leaf.NotBefore) / 2)
	if !due.Equal(midpoint.Add(time.Nanosecond)) {
		t.Fatalf("scheduled renewal at %v, want just after midpoint %v", due, midpoint)
	}

	dir := ipCertDir(cfg.DataDir)
	for path, mode := range map[string]os.FileMode{
		dir: 0700, filepath.Join(dir, "account.key"): 0600,
		filepath.Join(dir, "state.json"): 0600, filepath.Join(dir, "2001-db8--a.pem"): 0600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	account, err := m.store.accountKey()
	if err != nil {
		t.Fatal(err)
	}
	if first.PrivateKey.(*ecdsa.PrivateKey).Equal(account) {
		t.Fatal("certificate reused the IP ACME account key")
	}
	data, err := os.ReadFile(ipCertPath(dir, ipCertTestV6))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ipCertPath(dir, ipCertTestV4), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadIPCert(dir, ipCertTestV4); err == nil {
		t.Fatal("loaded a certificate for a different IP SAN")
	}

	cancel()
	clock.advance(first.Leaf.NotBefore.Add(24 * time.Hour))
	m = fakeIPManager(t, cfg, fake)
	loaded := m.ipCertificate(ipCertTestV6)
	if loaded == nil || loaded.Leaf.SerialNumber.Cmp(first.Leaf.SerialNumber) != 0 {
		t.Fatal("persisted certificate unavailable before the renewal workers start")
	}
	reloadedAccount, err := m.store.accountKey()
	if err != nil || !account.Equal(reloadedAccount) {
		t.Fatalf("IP ACME account key was not reused: %v", err)
	}
	startFakeIPManager(t, m)
	if next := awaitIPTest(t, clock.waits); !next.Equal(due) || fake.orders.Load() != 1 {
		t.Fatalf("valid boot reordered or scheduled the wrong midpoint: orders = %d, next = %v, want %v", fake.orders.Load(), next, due)
	}
	clock.advance(midpoint)
	if fake.orders.Load() != 1 {
		t.Fatal("renewal began with half the certificate lifetime remaining")
	}
	clock.advance(due)
	next := awaitIPTest(t, clock.waits)
	renewed := m.ipCertificate(ipCertTestV6)
	if renewed == nil || renewed.Leaf.SerialNumber.Cmp(first.Leaf.SerialNumber) == 0 ||
		renewed.PrivateKey.(*ecdsa.PrivateKey).Equal(first.PrivateKey) || !next.After(due) || fake.orders.Load() != 2 {
		t.Fatalf("renewal below half life failed, orders = %d", fake.orders.Load())
	}
}

func TestIPCertBackoffAndRestart(t *testing.T) {
	clock := newFakeIPClock()
	cfg := IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV4.String()}, AcceptTOS: true}
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, cfg, fake)
	cancel := startFakeIPManager(t, m)
	renewAt := awaitIPTest(t, clock.waits)
	old := m.ipCertificate(ipCertTestV4)
	if old == nil {
		t.Fatal("missing initial certificate")
	}
	cancel()

	failing := &fakeIPACME{clock: clock, beforeOrder: func(context.Context, string) error {
		return errors.New("CA connection failure")
	}}
	clock.advance(renewAt)
	m = fakeIPManager(t, cfg, failing)
	cancel = startFakeIPManager(t, m)
	for i, minutes := range []int{10, 20, 40, 80, 160, 320, 360, 360} {
		next := awaitIPTest(t, clock.waits)
		want := clock.Now().Add(time.Duration(minutes) * time.Minute)
		if !next.Equal(want) {
			t.Fatalf("failure %d retry at %v, want %v", i+1, next, want)
		}
		state, err := readIPCertState(m.store.dir)
		if err != nil {
			t.Fatal(err)
		}
		got := state[ipCertTestV4.String()]
		if !got.LastAttempt.Equal(clock.Now()) || !got.NextAttempt.Equal(next) || got.ConsecutiveFailures != i+1 || got.LastError == "" {
			t.Fatalf("failure %d disk state = %+v", i+1, got)
		}
		if i == 0 {
			cancel()
			m = fakeIPManager(t, cfg, failing)
			cancel = startFakeIPManager(t, m)
			if resumed := awaitIPTest(t, clock.waits); !resumed.Equal(next) || failing.orders.Load() != 1 {
				t.Fatalf("restart changed the pending backoff: next = %v, orders = %d", resumed, failing.orders.Load())
			}
		}
		gotCert := m.ipCertificate(ipCertTestV4)
		if gotCert == nil || gotCert.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) != 0 {
			t.Fatal("failed renewal dropped the usable certificate")
		}
		if i < 7 {
			clock.advance(next)
		}
	}
	cancel()
	clock.advance(old.Leaf.NotAfter)
	if m.ipCertificate(netip.Addr{}) != nil {
		t.Fatal("served the expired certificate during backoff")
	}
}

func TestIPCertWorkersAreIndependentAndCancelable(t *testing.T) {
	blocked := make(chan struct{})
	stopped := make(chan struct{})
	clock := newFakeIPClock()
	fake := &fakeIPACME{clock: clock, beforeOrder: func(ctx context.Context, ip string) error {
		if ip != ipCertTestV4.String() {
			return nil
		}
		close(blocked)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}}
	m := fakeIPManager(t, IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV4.String(), ipCertTestV6.String()}, AcceptTOS: true}, fake)
	cancel := startFakeIPManager(t, m)
	awaitIPTest(t, blocked)
	awaitIPTest(t, clock.waits)
	if m.certsForTest(ipCertTestV4) != nil || m.certsForTest(ipCertTestV6) == nil {
		t.Fatal("the blocked IPv4 order prevented independent IPv6 issuance")
	}
	cancel()
	awaitIPTest(t, stopped)
}

func TestIPCertNoRegistrationWithoutTOS(t *testing.T) {
	clock := newFakeIPClock()
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV4.String()}}, fake)
	startFakeIPManager(t, m)
	awaitIPTest(t, clock.waits)
	if fake.registrations.Load() != 0 || fake.orders.Load() != 0 {
		t.Fatal("ACME client used without TOS agreement")
	}
	if _, err := os.Stat(filepath.Join(m.store.dir, "account.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected account key file without TOS agreement: %v", err)
	}
}

func (m *IPCertManager) certsForTest(ip netip.Addr) *tls.Certificate {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.certs[ip]
}
