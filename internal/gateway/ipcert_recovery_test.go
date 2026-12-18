package gateway

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testIPCertDirectory = "https://ca.example/directory"

func readTestIPCertState(t *testing.T, m *IPCertManager, ip netip.Addr) ipCertState {
	t.Helper()
	state, err := readIPCertState(m.store.dir)
	if err != nil {
		t.Fatal(err)
	}
	return state[ip.String()]
}

func TestIPCertPersistsAttemptBeforeCAContact(t *testing.T) {
	clock := newFakeIPClock()
	begun := make(chan struct{})
	fake := &fakeIPACME{clock: clock, beforeOrder: func(ctx context.Context, _ string) error {
		close(begun)
		<-ctx.Done()
		return ctx.Err()
	}}
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory, IPs: []string{ip.String()}, AcceptTOS: true}
	m := fakeIPManager(t, cfg, fake)
	path := filepath.Join(m.store.dir, "state.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	cancel := startFakeIPManager(t, m)
	var retry time.Time
	delays := []int{10, 20, 40, 80, 160, 320, 360, 360}
	for i, minutes := range delays {
		// Race each sleep against CA contact so a missing guard fails
		// immediately even if the fake order blocks.
		select {
		case <-begun:
			t.Fatal("contacted the CA before the attempt could be written")
		case <-time.After(15 * time.Second):
			t.Fatal("worker did not schedule a retry for the storage error")
		case retry = <-clock.waits:
		}
		want := clock.Now().Add(time.Duration(minutes) * time.Minute)
		if !retry.Equal(want) || fake.registrations.Load() != 0 || fake.orders.Load() != 0 {
			t.Fatalf("failed provisional write: retry %v, want %v, registrations %d, orders %d",
				retry, want, fake.registrations.Load(), fake.orders.Load())
		}
		if i < len(delays)-1 {
			clock.advance(retry)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock.advance(retry)
	awaitIPTest(t, begun)
	got := readTestIPCertState(t, m, ip)
	if !got.LastAttempt.Equal(retry) || !got.NextAttempt.Equal(retry.Add(10*time.Minute)) ||
		got.ConsecutiveFailures != 1 || got.AttemptDirectory != cfg.Directory {
		t.Fatalf("provisional state while order is blocked = %+v", got)
	}
	cancel()
	m.Wait()
	if after := readTestIPCertState(t, m, ip); after != got || after.LastError != "" {
		t.Fatalf("cancellation changed the attempt outcome: %+v", after)
	}
	restarted := &fakeIPACME{clock: clock}
	startFakeIPManager(t, fakeIPManager(t, cfg, restarted))
	if due := awaitIPTest(t, clock.waits); !due.Equal(got.NextAttempt) || restarted.registrations.Load() != 0 {
		t.Fatalf("restart retry at %v, registrations = %d", due, restarted.registrations.Load())
	}
}

func TestIPCertDirectoryChangeAndRestart(t *testing.T) {
	clock := newFakeIPClock()
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: "https://staging.example/directory", IPs: []string{ip.String()}, AcceptTOS: true}
	m := fakeIPManager(t, cfg, &fakeIPACME{clock: clock})
	cancel := startFakeIPManager(t, m)
	awaitIPTest(t, clock.waits)
	old := m.ipCertificate(ip)
	cancel()
	m.Wait()
	staging := cfg.Directory
	state := readTestIPCertState(t, m, ip)
	if state.Issuer != staging {
		t.Fatalf("first saved pair issuer = %q, want %q", state.Issuer, staging)
	}
	// Both the saved pair's midpoint and the staging retry floor lie ahead.
	state.NextAttempt = clock.Now().Add(2 * time.Hour)
	state.ConsecutiveFailures = 3
	if err := m.store.record(ip, state); err != nil {
		t.Fatal(err)
	}
	cfg.Directory = testIPCertDirectory
	begun, release := make(chan struct{}), make(chan struct{})
	production := &fakeIPACME{clock: clock}
	production.beforeOrder = func(ctx context.Context, _ string) error {
		if production.orders.Load() != 1 {
			return nil
		}
		close(begun)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return errors.New("production CA temporarily unavailable")
		}
	}
	m = fakeIPManager(t, cfg, production)
	cancel = startFakeIPManager(t, m)
	select {
	case <-begun:
	case due := <-clock.waits:
		t.Fatalf("directory change delayed the first order until %v", due)
	case <-time.After(15 * time.Second):
		t.Fatal("production order did not start")
	}
	if served := m.ipCertificate(ip); served == nil || served.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) != 0 {
		t.Fatal("staging pair was withdrawn during replacement")
	}
	close(release)
	retry := awaitIPTest(t, clock.waits)
	if got := readTestIPCertState(t, m, ip); got.Issuer != staging || got.AttemptDirectory != cfg.Directory ||
		got.ConsecutiveFailures != 1 || got.LastError == "" || !retry.Equal(clock.Now().Add(10*time.Minute)) {
		t.Fatalf("failed replacement state = %+v, retry at %v", got, retry)
	}
	cancel()
	m.Wait()
	m = fakeIPManager(t, cfg, production)
	startFakeIPManager(t, m)
	if due := awaitIPTest(t, clock.waits); !due.Equal(retry) || production.orders.Load() != 1 {
		t.Fatalf("restart during replacement backoff: due %v, orders %d", due, production.orders.Load())
	}
	clock.advance(retry)
	awaitIPTest(t, clock.waits)
	if got := readTestIPCertState(t, m, ip); got.Issuer != cfg.Directory || got.LastError != "" || got.ConsecutiveFailures != 0 {
		t.Fatalf("successful replacement state = %+v", got)
	}
	newPair := m.ipCertificate(ip)
	diskPair, _, err := loadIPCert(m.store.dir, ip)
	if err != nil || newPair == nil || newPair.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) == 0 ||
		newPair.Leaf.SerialNumber.Cmp(diskPair.Leaf.SerialNumber) != 0 || production.orders.Load() != 2 {
		t.Fatalf("replacement was not stored and served: orders %d, load error %v", production.orders.Load(), err)
	}
}

func TestIPCertOrdersWithUnusablePEMAndSuccessState(t *testing.T) {
	for _, fixture := range []string{"missing", "wrong SAN"} {
		t.Run(fixture, func(t *testing.T) {
			clock := newFakeIPClock()
			ip := ipCertTestV4
			cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory,
				IPs: []string{ip.String(), ipCertTestV6.String()}, AcceptTOS: true}
			fake := &fakeIPACME{clock: clock}
			m := fakeIPManager(t, cfg, fake)
			cancel := startFakeIPManager(t, m)
			awaitIPTest(t, clock.waits)
			awaitIPTest(t, clock.waits)
			cancel()
			m.Wait()
			state := readTestIPCertState(t, m, ip)
			if !state.NextAttempt.Equal(clock.Now().Add(10 * time.Minute)) {
				t.Fatalf("success floor = %v, want a ten-minute gap", state.NextAttempt)
			}
			path := ipCertPath(m.store.dir, ip)
			if fixture == "missing" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				data, err := os.ReadFile(ipCertPath(m.store.dir, ipCertTestV6))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg.IPs = []string{ip.String()}
			if fixture == "missing" {
				clock.advance(state.NextAttempt.Add(-time.Minute))
			} else {
				clock.advance(clock.Now().Add(time.Hour))
			}
			m = fakeIPManager(t, cfg, fake)
			startFakeIPManager(t, m)
			if fixture == "missing" {
				if due := awaitIPTest(t, clock.waits); !due.Equal(state.NextAttempt) || fake.orders.Load() != 2 {
					t.Fatalf("missing PEM: retry at %v, want %v, total orders = %d", due, state.NextAttempt, fake.orders.Load())
				}
				clock.advance(state.NextAttempt)
			}
			awaitIPTest(t, clock.waits)
			if fake.orders.Load() != 3 || m.ipCertificate(ip) == nil {
				t.Fatalf("unusable PEM was not replaced at boot, total orders = %d", fake.orders.Load())
			}
		})
	}
}

func TestIPCertRetriesSavingIssuedPairLocally(t *testing.T) {
	clock := newFakeIPClock()
	ip := ipCertTestV4
	cfg := IPCertConfig{DataDir: t.TempDir(), Directory: testIPCertDirectory, IPs: []string{ip.String()}, AcceptTOS: true}
	fake := &fakeIPACME{clock: clock}
	m := fakeIPManager(t, cfg, fake)
	path := ipCertPath(m.store.dir, ip)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	startFakeIPManager(t, m)
	retry := awaitIPTest(t, clock.waits)
	served := m.ipCertificate(ip)
	if served == nil || fake.orders.Load() != 1 || !retry.Equal(clock.Now().Add(10*time.Minute)) {
		t.Fatalf("issued pair not served on write failure: retry at %v, orders %d", retry, fake.orders.Load())
	}
	if state := readTestIPCertState(t, m, ip); state.Issuer != "" || state.LastError == "" ||
		state.ConsecutiveFailures != 1 || !state.NextAttempt.Equal(ipCertRenewalTime(served.Leaf)) {
		t.Fatalf("state after failed PEM write = %+v", state)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock.advance(retry)
	if due := awaitIPTest(t, clock.waits); !due.Equal(ipCertRenewalTime(served.Leaf)) {
		t.Fatalf("renewal at %v after saving issued pair, want its midpoint", due)
	}
	saved, _, err := loadIPCert(m.store.dir, ip)
	if err != nil || fake.orders.Load() != 1 || m.ipCertificate(ip) != served ||
		saved.Leaf.SerialNumber.Cmp(served.Leaf.SerialNumber) != 0 {
		t.Fatalf("retry did not persist the same pair: orders %d, load error %v", fake.orders.Load(), err)
	}
	if state := readTestIPCertState(t, m, ip); state.Issuer != cfg.Directory || state.LastError != "" ||
		state.ConsecutiveFailures != 0 || !state.NextAttempt.Equal(retry.Add(10*time.Minute)) {
		t.Fatalf("state after retrying PEM write = %+v", state)
	}
}
