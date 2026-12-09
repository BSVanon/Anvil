package main

import (
	"io"
	"log/slog"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// wireV3Federation itself.
//
// federation_loops_test.go's tests exercise buildSyncConfiguration/
// resolveFederationTrackers directly; none of them call wireV3Federation, so
// a bug in its own gating (the actual review finding: the public_url == ""
// early return ran before named_peers was ever read) went uncaught. These
// three cover the fix spec's required scenarios (a)/(b)/(c) through
// wireV3Federation itself.
//
// All three pass nil for shipStore/slapStore/anvilStore/nodeWallet: in
// every scenario below, a correct implementation never dereferences them
// (scenario (a) returns before reading them at all; scenarios (b)/(c) are
// closedNetwork, where the Advertiser -- the only thing that touches them
// -- must never be constructed). A regression that still constructs the
// Advertiser under named_peers would nil-pointer panic on nodeWallet.Wallet()
// before this test's assertion even runs, which is a stronger failure
// signal than the explicit v3Eng.Advertiser == nil check these also make.
//
// Split from federation_loops_test.go to keep that file under the project's
// line-count cap; newSyncConfigTestEngine is defined there and shared here
// since both files are package main.
//
// wireV3Federation now returns a cancel func for whatever background
// loop(s) it started (previously on context.Background(), with no way for
// any caller to stop them -- including the scenario (b)/(c) calls below,
// each of which starts the GASP sync loop). Every call below routes its
// returned func through t.Cleanup so this file leaves nothing running past
// its own tests, same as a correctly behaving caller must.

// newFederationTestLogger returns a discard logger -- these tests assert on
// engine state, not log output (federation_loops_test.go's other tests
// already cover the log-content cases).
func newFederationTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newFederationTestWallet(t *testing.T) sdkwallet.Interface {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := sdkwallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	return wallet
}

// TestWireV3Federation_BothUnsetMatchesOriginalBehavior is the mutation
// check for fix-spec scenario (a): with named_peers and public_url both
// unset, wireV3Federation must return before touching the engine at all --
// identical to e63349f, before named_peers existed.
func TestWireV3Federation_BothUnsetMatchesOriginalBehavior(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
	// engine.NewEngine always fills a non-nil default LookupResolver itself
	// (engine.go: "if e.LookupResolver == nil { e.LookupResolver =
	// NewLookupResolver() }"), so "wireV3Federation touched nothing" must be
	// proved by reference equality to this pre-call value, not by nil.
	originalResolver := eng.LookupResolver
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	// cfg.Node.PublicURL and cfg.Overlay.NamedPeers both left unset.

	t.Cleanup(wireV3Federation(cfg, eng, nil, nil, nil, nil, nil, newFederationTestLogger()))

	if eng.Advertiser != nil {
		t.Errorf("Advertiser = %v, want nil (public_url unset, named_peers unset)", eng.Advertiser)
	}
	if eng.LookupResolver != originalResolver {
		t.Errorf("LookupResolver changed from its engine.NewEngine default, want untouched (wireV3Federation must return before wiring anything)")
	}
	if len(eng.SyncConfiguration) != 0 {
		t.Errorf("SyncConfiguration = %+v, want empty (engine.NewEngine's untouched default)", eng.SyncConfiguration)
	}
}

// TestWireV3Federation_NamedPeersWithoutPublicURL is the mutation check for
// fix-spec scenario (b), the brick's own motivating case ("peer only with
// named nodes, advertise nothing"): named_peers set, public_url unset. GASP
// sync must wire to the named peers; the advertiser must never be
// constructed.
func TestWireV3Federation_NamedPeersWithoutPublicURL(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	// Loopback ports nothing listens on, not DNS names: this starts the
	// real GASP sync loop (asserted below via SyncConfiguration), whose
	// first attempt must fail with an immediate local connection refusal
	// rather than depend on, or wait on, outbound DNS/network access --
	// relevant now that this loop's goroutine is a correctness property
	// CancelStopsBackgroundLoops below measures across tests in this file.
	cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1", "http://127.0.0.1:2"}
	// cfg.Node.PublicURL left unset -- this is the review's exact finding:
	// wireV3Federation used to return here before ever reading NamedPeers.

	t.Cleanup(wireV3Federation(cfg, eng, nil, nil, nil, nil, nil, newFederationTestLogger()))

	if eng.Advertiser != nil {
		t.Errorf("Advertiser = %v, want nil (named_peers set -- advertiser must never run under it)", eng.Advertiser)
	}
	if eng.LookupResolver == nil {
		t.Error("LookupResolver = nil, want wired (named_peers must still enable GASP sync with no public_url)")
	}
	wantPeers := cfg.Overlay.NamedPeers
	if !reflect.DeepEqual(eng.SHIPTrackers, wantPeers) || !reflect.DeepEqual(eng.SLAPTrackers, wantPeers) {
		t.Errorf("SHIPTrackers=%v SLAPTrackers=%v, want both %v", eng.SHIPTrackers, eng.SLAPTrackers, wantPeers)
	}
	if len(eng.SyncConfiguration) != 3 {
		t.Fatalf("SyncConfiguration has %d topics, want 3", len(eng.SyncConfiguration))
	}
	for _, name := range []string{"tm_ship", "tm_slap", "tm_uhrp"} {
		got := eng.SyncConfiguration[name]
		if got.Type != engine.SyncConfigurationPeers || len(got.Peers) != 0 {
			t.Errorf("topic %q = %+v, want peerless SyncConfigurationPeers", name, got)
		}
	}
}

// TestWireV3Federation_NamedPeersWithPublicURLStillNoAdvertiser is the
// mutation check for fix-spec scenario (c): named_peers AND public_url both
// set. The advertiser must still never be constructed -- public_url being
// set must not re-enable it, because any advert it submits reaches
// engine.Broadcaster/ARC unconditionally (main.go wires Broadcaster
// regardless of named_peers) and would permanently link this node's
// identity on the public chain, the exact outcome closed-network mode
// exists to prevent.
func TestWireV3Federation_NamedPeersWithPublicURLStillNoAdvertiser(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	// See the loopback-not-DNS comment in NamedPeersWithoutPublicURL above;
	// PublicURL below is never dialed on this path (no Advertiser), so it
	// keeps its original value.
	cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"}
	cfg.Node.PublicURL = "https://this-node.example" // set -- must not matter

	t.Cleanup(wireV3Federation(cfg, eng, nil, nil, nil, nil, nil, newFederationTestLogger()))

	if eng.Advertiser != nil {
		t.Errorf("Advertiser = %v, want nil even with public_url set (named_peers wins; see advertiser.go NewAdvertiser / main.go's unconditional Broadcaster wiring)", eng.Advertiser)
	}
	if eng.LookupResolver == nil {
		t.Error("LookupResolver = nil, want wired")
	}
	for _, name := range []string{"tm_ship", "tm_slap", "tm_uhrp"} {
		got := eng.SyncConfiguration[name]
		if got.Type != engine.SyncConfigurationPeers || len(got.Peers) != 0 {
			t.Errorf("topic %q = %+v, want peerless SyncConfigurationPeers", name, got)
		}
	}
}

func TestWireV3Federation_UnlistedNeverCreatesCanonicalAdvertiser(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.SHIPTrackers = []string{"http://127.0.0.1:1"}
	cfg.Overlay.SLAPTrackers = []string{"http://127.0.0.1:1"}
	cfg.Node.PublicURL = "https://node.invalid"
	cfg.Mesh.Unlisted = true

	t.Cleanup(wireV3Federation(cfg, eng, nil, nil, nil, nil, nil, newFederationTestLogger()))

	if eng.Advertiser != nil {
		t.Fatalf("Advertiser = %v, want nil for an unlisted node", eng.Advertiser)
	}
	if eng.LookupResolver == nil || len(eng.SyncConfiguration) != 3 {
		t.Fatal("unlisted mode disabled inbound federation or GASP sync")
	}
}

// TestWireV3Federation_NamedPeersSanitizesBlankEntries is the mutation check
// for named_peers: blank/whitespace-only entries must not count as
// "named_peers is set", mirroring allowed_peers' own sanitization
// (internal/gossip/allowlist.go's newPeerAllowlist).
func TestWireV3Federation_NamedPeersSanitizesBlankEntries(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_uhrp"}, nil, nil)
	originalResolver := eng.LookupResolver // see BothUnsetMatchesOriginalBehavior
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.NamedPeers = []string{"  ", "\t", ""}
	// public_url also unset: if sanitization didn't strip these down to
	// empty, wiring would proceed as closedNetwork; if it did, this must
	// behave exactly like TestWireV3Federation_BothUnsetMatchesOriginalBehavior.

	t.Cleanup(wireV3Federation(cfg, eng, nil, nil, nil, nil, nil, newFederationTestLogger()))

	if eng.LookupResolver != originalResolver {
		t.Error("LookupResolver changed from its engine.NewEngine default, want untouched -- blank-only named_peers must sanitize to unset")
	}
	if len(eng.SyncConfiguration) != 0 {
		t.Errorf("SyncConfiguration = %+v, want empty -- blank-only named_peers must sanitize to unset", eng.SyncConfiguration)
	}
}

// TestWireV3Federation_CancelStopsBackgroundLoops is the leak-regression
// test for the cancelable-context fix: wireV3Federation's background
// loops (runSyncAdvertisements, runGASPSync) used to run on
// context.Background(), which nothing could ever stop -- including every
// scenario-(b)/(c) call above, each of which starts the GASP sync loop and,
// before this fix, would leak it for the rest of the test binary's life.
// Proves the returned cancel func actually stops the loop it started: the
// named-peer GASP loop's goroutine (found by its stack frame; the code
// offers no done channel) appears once wired and is gone once cancelled.
//
// Uses named_peers pointed at a loopback port nothing listens on
// (127.0.0.1:1, a reserved port) rather than a DNS name: GASP sync's first
// attempt then fails with an immediate local connection refusal, with no
// DNS lookup and no dependency on outbound network access, so this test's
// timing reflects only the fix under test. Scenario (b) (named_peers set,
// public_url unset) is used so nodeWallet can stay nil -- no Advertiser is
// constructed, and the only loop wireV3Federation starts is runGASPSync.
//
// It first waits for any earlier test's loop to finish exiting: each
// scenario-(b)/(c) test above starts its own with `go`, and that goroutine
// can still be in flight when this test starts.
func TestWireV3Federation_CancelStopsBackgroundLoops(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_uhrp"}, nil, nil)
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"}

	// Earlier tests in this file cancel their loops on cleanup, but a loop
	// may still be winding down; wait for none so the count below is ours.
	waitGASPLoops(t, "before wiring", func(n int) bool { return n == 0 }, 30*time.Second)

	cancel := wireV3Federation(cfg, eng, nil, nil, nil, nil, newFederationTestWallet(t), newFederationTestLogger())

	waitGASPLoops(t, "after wiring", func(n int) bool { return n == 1 }, 30*time.Second)

	cancel()

	waitGASPLoops(t, "after cancel", func(n int) bool { return n == 0 }, 30*time.Second)
}

// gaspLoopGoroutines counts goroutines currently inside the named-peer GASP
// sync loop, by its frame in a full stack dump. Counting that one frame
// rather than runtime.NumGoroutine() keeps the measurement independent of
// unrelated goroutines (other tests' winding-down workers, http transports,
// the scheduler's timing) that make a whole-process count noisy under load.
func gaspLoopGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, ".runNamedPeerGASPSyncWithTimeout(") {
			count++
		}
	}
	return count
}

// waitGASPLoops polls until the loop goroutine count satisfies ok, failing
// the test once the (deliberately generous) timeout elapses. The deadline
// only bounds how long a broken build can hang the test; a healthy loop
// reaches the state as soon as the scheduler runs it, however loaded the host.
func waitGASPLoops(t *testing.T, what string, ok func(int) bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := -1
	for time.Now().Before(deadline) {
		last = gaspLoopGoroutines()
		if ok(last) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: GASP sync loop goroutines = %d after %s", what, last, timeout)
}
