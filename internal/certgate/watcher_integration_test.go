package certgate

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// This file proves the three direct Check call sites (Gate.verify/Verify,
// Gate.Admitted's recheck, and Gate.RestoreAdmission) end to end against a
// real *spendwatch.Watcher — not the hand-rolled fakeWatcher the rest of
// this package's tests use — so the verified-resolution path spendwatch
// now owns (internal/spendwatch/providers.go) is proven wired in, not just
// unit-tested in isolation. The hostile/genuine spend pairs reuse
// propertySpend and propertyTransactionSource from
// properties_revocation_test.go, the same building blocks the package's
// existing SpendVerifier property tests use.

func jsonReply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

const bitailsUnspent = `{"status":"exists","spent":false}`

func bananaSpent(spender string) string {
	return `{"spent":true,"spentTxid":"` + spender + `","spendScope":"confirmed"}`
}

// newRealGate wires a *Gate to a real *spendwatch.Watcher exactly as
// production does: one script verifier over src, and two stub providers
// (BananaBlocks first, Bitails second) standing in for the configured
// provider order, so a provider with nothing usable (hostile or
// otherwise) is bypassed in favor of the next one, exactly as resolve
// (internal/spendwatch/providers.go) does live.
func newRealGate(t *testing.T, src spendwatch.TransactionSource, bananaBlocks, bitails http.HandlerFunc, alter func(*Config)) (*Gate, certFixture) {
	t.Helper()
	bbSrv := httptest.NewServer(bananaBlocks)
	t.Cleanup(bbSrv.Close)
	biSrv := httptest.NewServer(bitails)
	t.Cleanup(biSrv.Close)
	order := []string{txsource.BananaBlocks, txsource.Bitails}
	providers, err := txsource.NewProviders(order, txsource.URLOverrides{BananaBlocks: bbSrv.URL, Bitails: biSrv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	watch := spendwatch.New(spendwatch.Config{Verifier: SpendVerifier(src)})
	watch.SetProviders(providers, order)

	f := newCertFixture(t)
	cfg := Config{
		Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: watch,
	}
	if alter != nil {
		alter(&cfg)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return g, f
}

// TestWatcherVerifyRejectsOnlyAGenuineSpend covers gate.go's admission
// site: a hostile "spent" claim (here, a spender that can never be
// fetched — the "wrong hash" shape, since a forged txid resolves to
// nothing) must not reject admission; a genuine, script-valid spend must.
func TestWatcherVerifyRejectsOnlyAGenuineSpend(t *testing.T) {
	t.Run("hostile spend claim does not reject admission", func(t *testing.T) {
		source, spend := propertySpend(script.Script{script.OpTRUE})
		op := &transaction.Outpoint{Txid: *source.TxID(), Index: 0}
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
		}}
		hostileSpender := strings.Repeat("f", 64) // syntactically valid, never fetchable
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(hostileSpender)), jsonReply(bitailsUnspent), nil)
		cert := f.certificate(t, f.subject.PubKey(), op)
		if err := gate.Verify(t.Context(), f.subject.PubKey(), cert); err != nil {
			t.Fatalf("hostile spend claim rejected admission: %v", err)
		}
	})

	t.Run("genuine spend rejects admission", func(t *testing.T) {
		source, spend := propertySpend(script.Script{script.OpTRUE})
		op := &transaction.Outpoint{Txid: *source.TxID(), Index: 0}
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
		}}
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(spend.TxID().String())), jsonReply(bitailsUnspent), nil)
		cert := f.certificate(t, f.subject.PubKey(), op)
		err := gate.Verify(t.Context(), f.subject.PubKey(), cert)
		if err == nil || !strings.Contains(err.Error(), ErrRevoked.Error()) {
			t.Fatalf("genuine spend did not reject admission for being revoked: %v", err)
		}
	})
}

// TestWatcherAdmittedRecheckRevokesOnlyAGenuineSpend covers cache.go's
// recheck of an existing admission: a hostile "spent" claim (here, a
// claimed spender that fetches fine but whose own input points at an
// unrelated outpoint — the "no matching input" shape) must leave the
// admission in place; a genuine, script-valid spend must revoke it.
//
// Each case seeds the admission directly with gate.remember (the same
// unexported helper TestAdmissionCacheProperties uses), already expired,
// rather than establishing it through a first live Check and advancing a
// clock: spendwatch's own unspent-TTL cache is keyed by the real wall
// clock, so two live Checks for the same outpoint moments apart would
// have the second one answered from spendwatch's cache, never reaching
// the stub providers at all. Seeding means Admitted's recheck is the one
// and only live Check this watcher ever makes for that outpoint.
func TestWatcherAdmittedRecheckRevokesOnlyAGenuineSpend(t *testing.T) {
	t.Run("hostile spend claim (no matching input) does not revoke", func(t *testing.T) {
		source, spend := propertySpend(script.Script{script.OpTRUE})
		op := &transaction.Outpoint{Txid: *source.TxID(), Index: 0}
		// A different lock script than source's, so this pair hashes
		// differently and is genuinely unrelated rather than an
		// accidental byte-for-byte duplicate of source/spend.
		otherSource, otherSpend := propertySpend(script.Script{script.OpTRUE, script.OpNOP})
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
			otherSource.TxID().String(): otherSource, otherSpend.TxID().String(): otherSpend,
		}}
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(otherSpend.TxID().String())), jsonReply(bitailsUnspent), nil)
		identity := hex.EncodeToString(f.subject.PubKey().Compressed())
		key := cacheKey{identity: identity, typ: f.typ, outpoint: op.String()}
		if err := gate.remember(key, op.String(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if !gate.Admitted(t.Context(), identity) {
			t.Fatal("hostile spend claim (no matching input) revoked the admission on recheck")
		}
	})

	t.Run("genuine spend revokes", func(t *testing.T) {
		source, spend := propertySpend(script.Script{script.OpTRUE})
		op := &transaction.Outpoint{Txid: *source.TxID(), Index: 0}
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
		}}
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(spend.TxID().String())), jsonReply(bitailsUnspent), nil)
		identity := hex.EncodeToString(f.subject.PubKey().Compressed())
		key := cacheKey{identity: identity, typ: f.typ, outpoint: op.String()}
		if err := gate.remember(key, op.String(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if gate.Admitted(t.Context(), identity) {
			t.Fatal("genuine spend did not revoke the admission on recheck")
		}
	})
}

// TestWatcherRestoreAdmissionRefusesOnlyAGenuineSpend covers cache.go's
// RestoreAdmission: a hostile "spent" claim (here, a correctly-referenced
// input against a lock that accepts nothing — the "junk unlocking script"
// shape) must not refuse the restore; a genuine, script-valid spend must.
func TestWatcherRestoreAdmissionRefusesOnlyAGenuineSpend(t *testing.T) {
	t.Run("hostile spend claim does not refuse the restore", func(t *testing.T) {
		locked, invalidSpend := propertySpend(script.Script{script.OpFALSE})
		op := &transaction.Outpoint{Txid: *locked.TxID(), Index: 0}
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			locked.TxID().String(): locked, invalidSpend.TxID().String(): invalidSpend,
		}}
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(invalidSpend.TxID().String())), jsonReply(bitailsUnspent), nil)
		identity := hex.EncodeToString(f.subject.PubKey().Compressed())
		if err := gate.RestoreAdmission(t.Context(), identity, op.String()); err != nil {
			t.Fatalf("hostile spend claim refused the restore: %v", err)
		}
	})

	t.Run("genuine spend refuses the restore", func(t *testing.T) {
		source, spend := propertySpend(script.Script{script.OpTRUE})
		op := &transaction.Outpoint{Txid: *source.TxID(), Index: 0}
		src := propertyTransactionSource{txs: map[string]*transaction.Transaction{
			source.TxID().String(): source, spend.TxID().String(): spend,
		}}
		gate, f := newRealGate(t, src, jsonReply(bananaSpent(spend.TxID().String())), jsonReply(bitailsUnspent), nil)
		identity := hex.EncodeToString(f.subject.PubKey().Compressed())
		if err := gate.RestoreAdmission(t.Context(), identity, op.String()); !errors.Is(err, ErrRevoked) {
			t.Fatalf("genuine spend did not refuse the restore with ErrRevoked: %v", err)
		}
	})
}
