package certgate

import (
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// This file proves the three direct Check call sites (Gate.Verify,
// Gate.Admitted's recheck, and Gate.RestoreAdmission) end to end against a
// real *spendwatch.Watcher on the Providers path, not the hand-rolled
// fakeWatcher the rest of this package's tests use: every hostile shape of
// claimed spend (revocationMatrix) is refused at each site, in both
// revocation modes, and only a genuine, script-valid spend revokes.

// revocationModes are both of Config.RevocationCheck's values.
var revocationModes = []string{"strict", "lazy"}

// stepClock is a settable clock for Config.Now.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// newRealGate wires a *Gate to a real *spendwatch.Watcher as production
// does: one script verifier over src, installed with the providers when
// the Watcher is built, and a provider order with BananaBlocks first and
// Bitails after it, so a claim that does not verify is passed over for
// the next provider's answer. tune, when given, adjusts the watcher's
// config before it is built.
func newRealGate(t *testing.T, src TransactionSource, stub *claimStub, mode string, clock *stepClock, tune ...func(*spendwatch.Config)) (*Gate, certFixture) {
	t.Helper()
	watchCfg := spendwatch.Config{
		RequestGap: time.Millisecond, Verifier: SpendVerifier(src),
		Providers: stub.providers(t, txsource.BananaBlocks, txsource.Bitails),
	}
	for _, fn := range tune {
		fn(&watchCfg)
	}
	watch := spendwatch.New(watchCfg)
	f := newCertFixture(t)
	cfg := Config{
		Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: mode, Recheck: time.Hour, Watcher: watch,
	}
	if clock != nil {
		cfg.Now = clock.Now
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return g, f
}

// TestWatcherVerifyRejectsOnlyAGenuineSpend covers Verify's admission
// check: no hostile claim rejects admission; a genuine spend does.
func TestWatcherVerifyRejectsOnlyAGenuineSpend(t *testing.T) {
	for _, mode := range revocationModes {
		for _, c := range revocationMatrix() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				gate, f := newRealGate(t, c.src, newClaimStub(t, txsource.BananaBlocks, c.spender), mode, nil)
				err := gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), c.outpoint))
				if c.genuine {
					if err == nil || !strings.Contains(err.Error(), ErrRevoked.Error()) {
						t.Fatalf("a genuine spend did not reject admission as revoked: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("a hostile claim rejected admission: %v", err)
				}
			})
		}
	}
}

// TestWatcherVerifyAdmitsEveryValidCertificateBackToBack (the review's exp
// I): strict mode, every provider honest, five new admissions one straight
// after another, more than the providers' pacing allows at once. Every one
// is admitted, with no failed check: pacing delays a check, never fails it.
func TestWatcherVerifyAdmitsEveryValidCertificateBackToBack(t *testing.T) {
	gate, f := newRealGate(t, propertyTransactionSource{}, newClaimStub(t, "", ""), "strict", nil)
	for i := 0; i < 5; i++ {
		subject, _ := ec.NewPrivateKey()
		outpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte{'v', byte(i)}), Index: 0}
		if err := gate.Verify(t.Context(), subject.PubKey(), f.certificate(t, subject.PubKey(), outpoint)); err != nil {
			t.Fatalf("admission %d of 5 was refused: %v", i+1, err)
		}
	}
	if n := gate.Stats()["certgate_check_errors"]; n != 0 {
		t.Fatalf("certgate_check_errors = %d, want 0", n)
	}
}

// TestWatcherAdmittedRecheckRevokesOnlyAGenuineSpend covers Admitted's
// recheck of an expired admission: no hostile claim revokes it; a genuine
// spend does. Each admission is seeded already expired with remember, so
// the recheck is the only Check this watcher makes for that outpoint (its
// own cache never answers it).
func TestWatcherAdmittedRecheckRevokesOnlyAGenuineSpend(t *testing.T) {
	for _, mode := range revocationModes {
		for _, c := range revocationMatrix() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				gate, f := newRealGate(t, c.src, newClaimStub(t, txsource.BananaBlocks, c.spender), mode, nil)
				identity := hex.EncodeToString(f.subject.PubKey().Compressed())
				key := cacheKey{identity: identity, typ: f.typ, outpoint: c.outpoint.String()}
				if err := gate.remember(key, c.outpoint.String(), time.Now().Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				if admitted := gate.Admitted(t.Context(), identity); admitted == c.genuine {
					t.Fatalf("admitted=%v after the recheck; a genuine spend must revoke, a hostile claim must not", admitted)
				}
			})
		}
	}
}

// TestWatcherRestoreAdmissionRefusesOnlyAGenuineSpend covers
// RestoreAdmission: a genuine spend gives ErrRevoked; a hostile claim
// restores the admission, watched and pinned.
func TestWatcherRestoreAdmissionRefusesOnlyAGenuineSpend(t *testing.T) {
	for _, mode := range revocationModes {
		for _, c := range revocationMatrix() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				gate, f := newRealGate(t, c.src, newClaimStub(t, txsource.BananaBlocks, c.spender), mode, nil)
				identity := hex.EncodeToString(f.subject.PubKey().Compressed())
				err := gate.RestoreAdmission(t.Context(), identity, c.outpoint.String())
				if c.genuine {
					if !errors.Is(err, ErrRevoked) {
						t.Fatalf("a genuine spend did not refuse the restore with ErrRevoked: %v", err)
					}
					if gate.AdmissionMatches(identity, c.outpoint.String()) {
						t.Fatal("a revoked admission was restored")
					}
					return
				}
				if err != nil {
					t.Fatalf("a hostile claim refused the restore: %v", err)
				}
				if !gate.AdmissionMatches(identity, c.outpoint.String()) || !gate.Admitted(t.Context(), identity) {
					t.Fatal("the restored admission is not current and pinned")
				}
			})
		}
	}
}

// TestWatcherRestoreKeepsTheAdmissionWhenTheCheckFails: when the restore's
// revocation check cannot be made (every provider failing), the admission
// is restored in either mode, pinned, with its next check due within
// lazyRetry, and the result wraps ErrRestoredUnchecked, never ErrRevoked.
// That next check, once the providers answer, finds it unspent and keeps
// it for the full recheck interval.
func TestWatcherRestoreKeepsTheAdmissionWhenTheCheckFails(t *testing.T) {
	for _, mode := range revocationModes {
		t.Run(mode, func(t *testing.T) {
			c := revocationMatrix()[0] // a real outpoint; no provider will answer for it
			stub := newClaimStub(t, txsource.BananaBlocks, c.spender)
			stub.set("", "", true)
			clock := &stepClock{now: time.Now()}
			gate, f := newRealGate(t, c.src, stub, mode, clock)
			identity := hex.EncodeToString(f.subject.PubKey().Compressed())
			outpoint := c.outpoint.String()

			err := gate.RestoreAdmission(t.Context(), identity, outpoint)
			if !errors.Is(err, ErrRestoredUnchecked) || errors.Is(err, ErrRevoked) {
				t.Fatalf("got %v, want ErrRestoredUnchecked", err)
			}
			if !gate.AdmissionMatches(identity, outpoint) || !gate.Admitted(t.Context(), identity) {
				t.Fatal("the admission was not restored, current and pinned")
			}
			key := cacheKey{identity: identity, typ: restoredAdmissionType, outpoint: canon(outpoint)}
			gate.mu.Lock()
			expires := gate.cache[key].expires
			gate.mu.Unlock()
			if expires.After(clock.Now().Add(lazyRetry)) {
				t.Fatalf("next check due %v from now, want within %v", expires.Sub(clock.Now()), lazyRetry)
			}
			if n := gate.Stats()["certgate_check_errors"]; n != 1 {
				t.Fatalf("certgate_check_errors = %d, want 1", n)
			}

			// The providers recover; once the short retry is due, the next
			// use of the admission checks it again and keeps it.
			stub.set("", "", false)
			before := stub.count()
			clock.advance(lazyRetry + time.Second)
			if !gate.Admitted(t.Context(), identity) {
				t.Fatal("the restored admission did not survive its recheck")
			}
			if stub.count() == before {
				t.Fatal("no revocation check was made when the short retry came due")
			}
			gate.mu.Lock()
			expires = gate.cache[key].expires
			gate.mu.Unlock()
			if want := clock.Now().Add(time.Hour); !expires.Equal(want) {
				t.Fatalf("after a clean recheck the admission expires %v from now, want the full hour", expires.Sub(clock.Now()))
			}
		})
	}
}
