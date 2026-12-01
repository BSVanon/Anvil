package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func newPinScopeServer(store *ordtracktest.Store, versions *pinFixVersions) (*gateway.ScopeIndex, *gateway.PinnedVersionView, *http.ServeMux) {
	server := content.NewServer("", rawSource{store}, nil, nil)
	index := gateway.NewScopeIndex(gateway.ScopeIndexConfig{Content: server, Versions: versions, Logger: slog.Default()})
	server.SetServePolicy(content.ServeScoped, index)
	view := gateway.NewPinnedVersionView(versions)
	server.SetVersions(view, time.Minute)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /content/{origin}", server.ServeContent)
	return index, view, mux
}

func buildAndStopPinScope(t *testing.T, index *gateway.ScopeIndex, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		index.Run(ctx)
	}()
	waitFor(t, "the initial pin scopes", ready)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out stopping the scope index")
	}
}

func requireScopedStatus(t *testing.T, mux http.Handler, outpoint, at string, want int) {
	t.Helper()
	if rec := serve(mux, "/content/"+outpoint); rec.Code != want {
		t.Fatalf("%s: GET /content/%s = %d %q, want %d", at, outpoint, rec.Code, rec.Body.String(), want)
	}
}

func TestPolicyFollowerPinMappingChangeKeepsUnrelatedScope(t *testing.T) {
	for _, tc := range []struct {
		name    string
		movePin bool
	}{
		{name: "O to U", movePin: true},
		{name: "NXDOMAIN after positive O"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet, store := ordtracktest.NewWallet(t), ordtracktest.NewStore()
			x := pinFixInscribe(t, wallet, store, "text/plain", "unrelated")
			w := pinFixInscribe(t, wallet, store, "text/html", "old unrelated")
			wLatest := pinFixInscribe(t, wallet, store, "text/html", `<a href="/content/`+x+`">unrelated</a>`)
			o := pinFixInscribe(t, wallet, store, "text/html", "old O")
			oLatest := pinFixInscribe(t, wallet, store, "text/html", "latest O")
			u := pinFixInscribe(t, wallet, store, "text/html", "old U")
			uLatest := pinFixInscribe(t, wallet, store, "text/html", "latest U")
			versions := &pinFixVersions{chains: map[string][]string{
				w: {w, wLatest}, o: {o, oLatest}, u: {u, uLatest},
			}, content: map[string]string{}}
			index, view, mux := newPinScopeServer(store, versions)
			path := filepath.Join(t.TempDir(), "sites.conf")
			if err := os.WriteFile(path, nil, 0o640); err != nil {
				t.Fatal(err)
			}
			allow := gateway.NewAllowlist(path, "", slog.Default())
			policy := &followerPolicyStub{
				origins: []string{w, o, u},
				pins:    map[string]sitesfile.Pin{o: {Kind: "pin-seq", Sequence: 0}},
				domains: map[string]string{"moving.example": o},
			}
			checking := false
			wantUDuringChange := http.StatusOK
			if tc.movePin {
				wantUDuringChange = http.StatusNotFound
			}
			follower := &policyFollower{
				set: followSet(nil, index, nil), allow: allow, policy: policy, versions: view, max: 10,
				pins: func(pins map[string]sitesfile.Pin) {
					index.SetPins(pins)
					if checking {
						requireScopedStatus(t, mux, x, "inside SetPins callback", http.StatusOK)
						requireScopedStatus(t, mux, uLatest, "inside SetPins callback", wantUDuringChange)
						if got, err := view.Latest(w); err != nil || got != wLatest {
							t.Fatalf("unrelated current version inside SetPins callback = %q, %v", got, err)
						}
					}
				},
			}
			start := time.Now()
			if !follower.step(context.Background(), start) {
				t.Fatal("initial follower step did not run")
			}
			buildAndStopPinScope(t, index, func() bool { return index.Has(x) && index.Has(o) && index.Has(uLatest) })
			requireScopedStatus(t, mux, x, "before mapping change", http.StatusOK)
			requireScopedStatus(t, mux, uLatest, "before mapping change", http.StatusOK)

			policy.pins = nil
			policy.domains = map[string]string{"moving.example": ""}
			if tc.movePin {
				policy.pins = map[string]sitesfile.Pin{u: {Kind: "pin-seq", Sequence: 0}}
				policy.domains["moving.example"] = u
			}
			checking = true
			if !follower.step(context.Background(), start.Add(trackedRefreshEvery)) {
				t.Fatal("mapping-change follower step did not run")
			}
			checking = false
			requireScopedStatus(t, mux, x, "after follower step", http.StatusOK)
			if got, err := view.Latest(w); err != nil || got != wLatest {
				t.Fatalf("unrelated current version = %q, %v", got, err)
			}
			if got, err := view.Latest(o); err != nil || got != oLatest {
				t.Fatalf("O current version after mapping change = %q, %v", got, err)
			}
			if tc.movePin {
				if got, err := view.Latest(u); err != nil || got != u {
					t.Fatalf("U current version after move = %q, %v", got, err)
				}
				requireScopedStatus(t, mux, uLatest, "after follower step", http.StatusNotFound)
			}

			buildAndStopPinScope(t, index, func() bool {
				return index.Has(x) && index.Has(oLatest) && (!tc.movePin || !index.Has(uLatest))
			})
			requireScopedStatus(t, mux, x, "after scope rebuild", http.StatusOK)
			requireScopedStatus(t, mux, oLatest, "after scope rebuild", http.StatusOK)
			if tc.movePin {
				requireScopedStatus(t, mux, uLatest, "after scope rebuild", http.StatusNotFound)
			}
		})
	}
}

func TestExplicitOriginReloadUpdatesPinsBeforeFollowerRuns(t *testing.T) {
	wallet, store := ordtracktest.NewWallet(t), ordtracktest.NewStore()
	x := pinFixInscribe(t, wallet, store, "text/plain", "unrelated")
	w := pinFixInscribe(t, wallet, store, "text/html", `<a href="/content/`+x+`">unrelated</a>`)
	origin := pinFixInscribe(t, wallet, store, "text/html", "old O")
	oLatest := pinFixInscribe(t, wallet, store, "text/html", "latest O")
	versions := &pinFixVersions{chains: map[string][]string{w: {w}, origin: {origin, oLatest}}, content: map[string]string{}}
	index, view, mux := newPinScopeServer(store, versions)
	path := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(path, []byte("origin "+origin+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow := gateway.NewAllowlist(path, "", slog.Default())
	follower := &policyFollower{
		set: followSet(nil, index, nil), allow: allow,
		policy: gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{})),
		pins:   index.SetPins, versions: view, max: 10, kick: make(chan struct{}, 1),
	}
	follower.set([]string{w, origin})
	allow.SetReloadHook(follower.reload)
	buildAndStopPinScope(t, index, func() bool { return index.Has(x) && index.Has(oLatest) })
	requireScopedStatus(t, mux, x, "before operator pin", http.StatusOK)

	if err := os.WriteFile(path, []byte("origin "+origin+" pin-seq 0\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	requireScopedStatus(t, mux, x, "after pin add", http.StatusOK)
	requireScopedStatus(t, mux, oLatest, "after pin add", http.StatusNotFound)
	if got, err := view.Latest(origin); err != nil || got != origin {
		t.Fatalf("current version after pin add = %q, %v", got, err)
	}
	buildAndStopPinScope(t, index, func() bool { return index.Has(x) && index.Has(origin) && !index.Has(oLatest) })

	if err := os.WriteFile(path, []byte("origin "+origin+" pin-seq 9\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	requireScopedStatus(t, mux, x, "after pin change", http.StatusOK)
	if _, err := view.Latest(origin); err == nil {
		t.Fatal("changed unprovable pin resolved to a current version")
	}
	if index.Has(origin) {
		t.Fatal("changed unprovable pin left the old origin scope published")
	}

	if err := os.WriteFile(path, []byte("origin "+origin+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	requireScopedStatus(t, mux, x, "after pin removal", http.StatusOK)
	if got, err := view.Latest(origin); err != nil || got != oLatest {
		t.Fatalf("current version after pin removal = %q, %v", got, err)
	}
	buildAndStopPinScope(t, index, func() bool { return index.Has(x) && index.Has(oLatest) })
	requireScopedStatus(t, mux, oLatest, "after unpinned scope rebuild", http.StatusOK)
}
