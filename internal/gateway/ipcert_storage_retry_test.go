package gateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIPCertUnsavedPairFloorSurvivesRestarts(t *testing.T) {
	clock := newFakeIPClock()
	start := clock.Now()
	fake := &fakeIPACME{clock: clock}
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory, IPs: []string{ip.String()}, AcceptTOS: true}
	m := fakeIPManager(t, cfg, fake)
	if err := os.Mkdir(ipCertPath(m.store.dir, ip), 0700); err != nil {
		t.Fatal(err)
	}
	cancel := startFakeIPManager(t, m)
	awaitIPTest(t, clock.waits)
	pair := m.ipCertificate(ip)
	if pair == nil {
		t.Fatal("issued pair missing from memory")
	}
	renewal := ipCertRenewalTime(pair.Leaf)
	cancel()
	m.Wait()
	for elapsed := 10 * time.Minute; elapsed <= 24*time.Hour; elapsed += 10 * time.Minute {
		clock.advance(start.Add(elapsed))
		m = fakeIPManager(t, cfg, fake)
		cancel = startFakeIPManager(t, m)
		due := awaitIPTest(t, clock.waits)
		cancel()
		m.Wait()
		if fake.orders.Load() != 1 || !due.Equal(renewal) {
			t.Errorf("restart at %v: total orders %d, due %v, want %v", elapsed, fake.orders.Load(), due, renewal)
			break
		}
	}
}

func TestIPCertReconcilesIssuerAfterInterruptedReplacement(t *testing.T) {
	const directoryA = "https://a.example/directory"
	const directoryB = "https://b.example/directory"
	for _, directory := range []string{directoryA, directoryB} {
		t.Run(directory, func(t *testing.T) {
			clock := newFakeIPClock()
			ip := ipCertTestV4
			cfg := IPCertConfig{DataDir: t.TempDir(), Directory: directoryA, IPs: []string{ip.String()}, AcceptTOS: true}
			fake := &fakeIPACME{clock: clock}
			m := fakeIPManager(t, cfg, fake)
			cancel := startFakeIPManager(t, m)
			awaitIPTest(t, clock.waits)
			cancel()
			m.Wait()

			cfg.Directory = directoryB
			m = fakeIPManager(t, cfg, fake)
			cancel, restore := startIPCertWithBlockedOutcome(t, m, fake)
			awaitIPTest(t, clock.waits)
			pair, issuer, err := loadIPCert(m.store.dir, ip)
			if err != nil || pair.Leaf.SerialNumber.Int64() != 2 || issuer != directoryB {
				t.Fatalf("replacement PEM issuer = %q, load error = %v", issuer, err)
			}
			cancel()
			m.Wait()
			restore()
			before := readTestIPCertState(t, m, ip)
			if before.Issuer != directoryA || before.AttemptDirectory != directoryB ||
				!before.NextAttempt.Equal(clock.Now().Add(10*time.Minute)) {
				t.Fatalf("state at interrupted write = %+v", before)
			}

			cfg.Directory = directory
			begun := make(chan struct{})
			fake.beforeOrder = func(ctx context.Context, _ string) error {
				close(begun)
				<-ctx.Done()
				return ctx.Err()
			}
			m = fakeIPManager(t, cfg, fake)
			if served := m.ipCertificate(ip); served == nil || served.Leaf.SerialNumber.Cmp(pair.Leaf.SerialNumber) != 0 {
				t.Fatal("replacement PEM was unavailable on restart")
			}
			before.Issuer = directoryB
			if after := readTestIPCertState(t, m, ip); after != before {
				t.Fatalf("reconciled state = %+v, want %+v", after, before)
			}
			cancel = startFakeIPManager(t, m)
			t.Cleanup(func() { cancel(); m.Wait() })
			select {
			case <-begun:
				if directory != directoryA {
					t.Fatal("reordered before the replacement pair's midpoint")
				}
				if served := m.ipCertificate(ip); served == nil || served.Leaf.SerialNumber.Cmp(pair.Leaf.SerialNumber) != 0 {
					t.Fatal("replacement pair was withdrawn while ordering from the original directory")
				}
			case due := <-clock.waits:
				if directory != directoryB || !due.Equal(ipCertRenewalTime(pair.Leaf)) || fake.orders.Load() != 2 {
					t.Fatalf("directory %s scheduled order at %v, total orders %d", directory, due, fake.orders.Load())
				}
			case <-time.After(15 * time.Second):
				t.Fatal("restart neither ordered nor scheduled renewal")
			}
		})
	}
}

func TestIPCertBlockedPEMRenewsThroughExpiry(t *testing.T) {
	clock := newFakeIPClock()
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory, IPs: []string{ip.String()}, AcceptTOS: true}
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, cfg, fake)
	if err := os.Mkdir(ipCertPath(m.store.dir, ip), 0700); err != nil {
		t.Fatal(err)
	}
	cancel := startFakeIPManager(t, m)
	t.Cleanup(func() { cancel(); m.Wait() })
	retry := awaitIPTest(t, clock.waits)
	first := m.ipCertificate(ip)
	if first == nil {
		t.Fatal("missing first in-memory certificate")
	}
	for period := int64(1); period <= 2; period++ {
		pair := m.ipCertificate(ip)
		if pair == nil || pair.Leaf.SerialNumber.Int64() != period {
			t.Fatalf("period %d did not start with a fresh pair", period)
		}
		renewal := ipCertRenewalTime(pair.Leaf)
		for attempt := 1; attempt <= 20 && clock.Now().Before(renewal); attempt++ {
			if fake.orders.Load() != period || m.ipCertificate(ip) != pair || !retry.After(clock.Now()) || retry.After(renewal) {
				t.Fatalf("period %d, retry %d at %v, renewal %v, total orders %d", period, attempt, retry, renewal, fake.orders.Load())
			}
			clock.advance(retry)
			retry = awaitIPTest(t, clock.waits)
		}
		if !clock.Now().Equal(renewal) || fake.orders.Load() != period+1 {
			t.Fatalf("period %d ended at %v, want %v, total orders %d", period, clock.Now(), renewal, fake.orders.Load())
		}
	}
	if !clock.Now().After(first.Leaf.NotAfter) || !retry.After(clock.Now()) || m.ipCertificate(ip) == nil {
		t.Fatalf("no fresh pair and future retry past first expiry %v", first.Leaf.NotAfter)
	}
}

func TestIPCertBlockedOutcomeReturnsToAttemptGuard(t *testing.T) {
	clock := newFakeIPClock()
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory, IPs: []string{ip.String()}, AcceptTOS: true}
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, cfg, fake)
	cancel, restore := startIPCertWithBlockedOutcome(t, m, fake)
	t.Cleanup(func() { cancel(); m.Wait() })
	awaitIPTest(t, clock.waits)
	pair, _, err := loadIPCert(m.store.dir, ip)
	if err != nil {
		t.Fatal(err)
	}
	renewal := ipCertRenewalTime(pair.Leaf)
	clock.advance(renewal)
	first := awaitIPTest(t, clock.waits)
	clock.advance(first)
	second := awaitIPTest(t, clock.waits)
	if !first.Equal(renewal.Add(10*time.Minute)) || !second.Equal(first.Add(20*time.Minute)) || fake.orders.Load() != 1 {
		t.Fatalf("attempt guard did not take over: retries %v and %v, total orders %d", first, second, fake.orders.Load())
	}
	restore()
	clock.advance(second)
	awaitIPTest(t, clock.waits)
	if fake.orders.Load() != 2 {
		t.Fatalf("renewal did not resume after state write recovered, total orders %d", fake.orders.Load())
	}
}

// Preserve the provisional state and block its replacement while the real PEM
// save completes. Restoring the file gives the disk state at the write boundary.
func startIPCertWithBlockedOutcome(t *testing.T, m *IPCertManager, fake *fakeIPACME) (context.CancelFunc, func()) {
	t.Helper()
	begun, release := make(chan struct{}), make(chan struct{})
	firstOrder := fake.orders.Load() + 1
	fake.beforeOrder = func(ctx context.Context, _ string) error {
		if fake.orders.Load() == firstOrder {
			close(begun)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return nil
	}
	cancel := startFakeIPManager(t, m)
	awaitIPTest(t, begun)
	path := filepath.Join(m.store.dir, "state.json")
	provisional := path + ".provisional"
	if err := os.Rename(path, provisional); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	close(release)
	return cancel, func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(provisional, path); err != nil {
			t.Fatal(err)
		}
	}
}
