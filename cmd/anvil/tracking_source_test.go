package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/spv"
)

// proofMap is a proof store holding the BEEFs it is given.
type proofMap map[string][]byte

func (p proofMap) GetBEEF(txid string) ([]byte, error) {
	if b, ok := p[txid]; ok {
		return b, nil
	}
	return nil, errors.New("not found")
}

// A transaction counts as mined only with a merkle path the node's own
// headers confirm, wherever the path came from.
func TestTrackSourceCountsOnlyProvenMined(t *testing.T) {
	w, chain, other := ordtracktest.NewWallet(t), ordtracktest.NewChain(), ordtracktest.NewChain()
	store := ordtracktest.NewStore()
	stored, fetched, forged, unmined, unknown := w.Fund(ordtracktest.Out{Sats: 1}), w.Fund(ordtracktest.Out{Sats: 2}),
		w.Fund(ordtracktest.Out{Sats: 3}), w.Fund(ordtracktest.Out{Sats: 4}), w.Fund(ordtracktest.Out{Sats: 5})
	chain.Mine(stored, fetched)
	other.Mine(forged) // a path to a block these headers do not hold
	store.Add(stored, fetched, forged, unmined)
	proofs := proofMap{stored.TxID().String(): ordtracktest.AtomicBEEF(t, stored), forged.TxID().String(): ordtracktest.AtomicBEEF(t, forged)}
	fetcher := &chainFetcher{store: store, beef: map[string][]byte{}}
	src := &trackSource{
		proofs: proofs, fetcher: fetcher, headers: chain,
		rawTx: func(ctx context.Context, txid string) ([]byte, error) {
			tx, err := store.Tx(ctx, txid)
			if err != nil {
				return nil, err
			}
			return tx.Bytes(), nil
		},
	}
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		txid  string
		want  ordtrack.Status
		proof bool
	}{
		{"proven by the proof store", stored.TxID().String(), ordtrack.Status{Known: true, Mined: true, Height: stored.MerklePath.BlockHeight}, true},
		{"proven by a fetched proof", fetched.TxID().String(), ordtrack.Status{Known: true, Mined: true, Height: fetched.MerklePath.BlockHeight}, true},
		{"a path these headers do not confirm", forged.TxID().String(), ordtrack.Status{Known: true}, false},
		{"not yet mined", unmined.TxID().String(), ordtrack.Status{Known: true}, false},
		{"unknown", unknown.TxID().String(), ordtrack.Status{}, false},
	} {
		st, err := src.Status(ctx, c.txid)
		if err != nil || st != c.want {
			t.Fatalf("%s: status %+v %v, want %+v", c.name, st, err, c.want)
		}
		if c.txid == unknown.TxID().String() {
			continue
		}
		tx, err := src.Tx(ctx, c.txid)
		if err != nil || tx.TxID().String() != c.txid || (tx.MerklePath != nil) != c.proof {
			t.Fatalf("%s: tx %v, path %v", c.name, err, tx != nil && tx.MerklePath != nil)
		}
	}

	// A fetched proof of another transaction, or none at all, proves nothing.
	fetcher.beef[forged.TxID().String()] = ordtracktest.AtomicBEEF(t, stored)
	if st, _ := src.Status(ctx, forged.TxID().String()); st.Mined {
		t.Fatal("another transaction's proof counted")
	}
	fetcher.beef[forged.TxID().String()] = []byte("not a BEEF")
	if st, _ := src.Status(ctx, forged.TxID().String()); st.Mined {
		t.Fatal("a broken proof counted")
	}
	// Without a tx-status path, a status is an error; a transaction is
	// still fetched, as an unmined one.
	fetcher.err = errors.New("upstream down")
	if _, err := src.Status(ctx, unmined.TxID().String()); err == nil {
		t.Fatal("a failed status lookup reported a status")
	}
	if tx, err := src.Tx(ctx, fetched.TxID().String()); err != nil || tx.MerklePath != nil {
		t.Fatalf("with the status path down: %v, path %v", err, tx != nil && tx.MerklePath != nil)
	}
}

// The follower reads the policy again when the sites file changes and
// every trackedRefreshEvery, and passes the configured origins first.
func TestPolicyFollowerReadsThePolicyAgain(t *testing.T) {
	a, b, conf := fmt.Sprintf("%064x_0", 1), fmt.Sprintf("%064x_1", 2), fmt.Sprintf("%064x_0", 3)
	path := filepath.Join(t.TempDir(), "sites.conf")
	write := func(body string, at time.Time) {
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	write("origin "+a+"\n", start.Add(-time.Hour))
	allow := gateway.NewAllowlist(path, "", slog.Default())
	var got [][]string
	f := &policyFollower{
		set:   func(o []string) { got = append(got, o) },
		allow: allow, policy: gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{})),
		configured: []string{conf}, max: 10,
	}
	ctx := context.Background()
	steps := []struct {
		at      time.Time
		edit    string
		stepped bool
		want    string
	}{
		{start, "", true, fmt.Sprint([]string{conf, a})},
		{start.Add(time.Second), "", false, ""},
		{start.Add(2 * time.Second), "origin " + a + "\norigin " + b + "\n", true, fmt.Sprint([]string{conf, a, b})},
		{start.Add(3 * time.Second), "", false, ""},
		{start.Add(2*time.Second + trackedRefreshEvery), "", true, fmt.Sprint([]string{conf, a, b})},
		{start.Add(2*time.Second + trackedRefreshEvery + time.Second), "origin " + b + "\n", true, fmt.Sprint([]string{conf, b})},
	}
	for i, s := range steps {
		if s.edit != "" {
			write(s.edit, start.Add(time.Duration(i)*time.Minute))
			allow.Reload()
		}
		if stepped := f.step(ctx, s.at); stepped != s.stepped {
			t.Fatalf("step %d: stepped %v", i, stepped)
		}
		if s.stepped && fmt.Sprint(got[len(got)-1]) != s.want {
			t.Fatalf("step %d: set %v, want %s", i, got[len(got)-1], s.want)
		}
	}
	if len(f.configured) != 1 {
		t.Fatal("the configured origins were changed")
	}
}

func TestPolicyFollowerReloadKeepsTrackedSetWithExpiredDomainCache(t *testing.T) {
	origin := fmt.Sprintf("%064x_0", 41)
	path := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(path, []byte("domain site.example\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow := gateway.NewAllowlist(path, "", slog.Default())
	var got [][]string
	var gotPins []map[string]sitesfile.Pin
	f := &policyFollower{
		set: func(origins []string) { got = append(got, origins) }, allow: allow,
		policy: gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{})), max: 10,
		pins: func(pins map[string]sitesfile.Pin) { gotPins = append(gotPins, pins) },
	}
	// The follower installed this mapping earlier; the new resolver's empty
	// cache represents its positive entry having expired before Reload.
	f.domainOrigin = map[string]string{"site.example": origin}
	f.set([]string{origin})
	allow.SetReloadHook(f.reload)
	if initial := got[0]; fmt.Sprint(initial) != fmt.Sprint([]string{origin}) {
		t.Fatalf("initial origins = %v", initial)
	}
	allow.Reload()
	if len(got) != 1 {
		t.Fatalf("Reload changed tracked origins: %v", got)
	}
	if len(gotPins) != 1 || len(gotPins[0]) != 0 {
		t.Fatalf("Reload pin policy = %#v", gotPins)
	}
}

type followerPolicyStub struct {
	origins []string
	pins    map[string]sitesfile.Pin
	domains map[string]string
}

func (p *followerPolicyStub) PinnedTrackedOriginsFor(context.Context, *gateway.Snapshot, int) ([]string, map[string]sitesfile.Pin, map[string]string) {
	return p.origins, p.pins, p.domains
}

func (p *followerPolicyStub) PinPolicyFor(context.Context, *gateway.Snapshot, map[string]string) map[string]sitesfile.Pin {
	return p.pins
}

func TestPolicyFollowerDNSMoveTransfersPinInLiveStep(t *testing.T) {
	oldOrigin, oldLatest := fmt.Sprintf("%064x_0", 51), fmt.Sprintf("%064x_0", 52)
	newOrigin, newLatest := fmt.Sprintf("%064x_0", 53), fmt.Sprintf("%064x_0", 54)
	allow := gateway.NewAllowlist(filepath.Join(t.TempDir(), "sites.conf"), "", slog.Default())
	policy := &followerPolicyStub{
		origins: []string{oldOrigin, newOrigin},
		pins:    map[string]sitesfile.Pin{oldOrigin: {Kind: "pin-seq", Sequence: 0}},
		domains: map[string]string{"moving.example": oldOrigin},
	}
	versions := &pinFixVersions{chains: map[string][]string{
		oldOrigin: {oldOrigin, oldLatest}, newOrigin: {newOrigin, newLatest},
	}}
	view := gateway.NewPinnedVersionView(versions)
	f := &policyFollower{set: func([]string) {}, allow: allow, policy: policy, versions: view, max: 10}
	start := time.Now()
	if !f.step(context.Background(), start) {
		t.Fatal("initial live step did not run")
	}
	policy.pins = map[string]sitesfile.Pin{newOrigin: {Kind: "pin-seq", Sequence: 0}}
	policy.domains = map[string]string{"moving.example": newOrigin}
	if !f.step(context.Background(), start.Add(trackedRefreshEvery)) {
		t.Fatal("DNS refresh live step did not run")
	}
	if got, err := view.Latest(oldOrigin); err != nil || got != oldLatest {
		t.Fatalf("old origin after move = %q, %v", got, err)
	}
	if got, err := view.Latest(newOrigin); err != nil || got != newOrigin {
		t.Fatalf("new origin after move = %q, %v", got, err)
	}
	if f.domainOrigin["moving.example"] != newOrigin {
		t.Fatalf("last-applied domains = %#v", f.domainOrigin)
	}
}

// ctxFetcher is a tx-status path that takes a context, as spv.ProofFetcher
// does; it answers only while the context is live.
type ctxFetcher struct{ chainFetcher }

func (f *ctxFetcher) TxStatusContext(ctx context.Context, txid string) (*spv.TxStatusResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.chainFetcher.TxStatus(txid)
}

// The tracker asks the tx-status path under its own context, so a tracker
// that is stopping does not wait out a broadcaster walk.
func TestTrackSourcePassesItsContextToTheStatusPath(t *testing.T) {
	w := ordtracktest.NewWallet(t)
	store := ordtracktest.NewStore()
	unmined := w.Fund(ordtracktest.Out{Sats: 1})
	store.Add(unmined)
	src := &trackSource{proofs: proofMap{}, fetcher: &ctxFetcher{chainFetcher{store: store}}, headers: ordtracktest.NewChain()}
	txid := unmined.TxID().String()
	if st, err := src.Status(context.Background(), txid); err != nil || st != (ordtrack.Status{Known: true}) {
		t.Fatalf("live context: status %+v, err %v; want known and unmined", st, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := src.Status(ctx, txid); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: err %v; want context.Canceled from the status path", err)
	}
}
