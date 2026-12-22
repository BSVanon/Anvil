package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type pinFixVersions struct {
	chains  map[string][]string
	content map[string]string
}

func (v *pinFixVersions) Latest(origin string) (string, error) {
	chain := v.chains[origin]
	if len(chain) == 0 {
		return "", content.ErrNotTracked
	}
	latest := chain[len(chain)-1]
	if at := v.content[latest]; at != "" {
		return at, nil
	}
	return latest, nil
}

func (v *pinFixVersions) At(origin string, seq int) (string, error) {
	loc, err := v.ResolveVersionAt(origin, seq)
	return loc.Outpoint, err
}

func (v *pinFixVersions) History(origin string) []string {
	return slices.Clone(v.chains[origin])
}

func (v *pinFixVersions) ResolveVersion(origin string, seq int) (string, string, bool, error) {
	loc, err := v.ResolveVersionAt(origin, seq)
	return loc.Outpoint, loc.ContentOutpoint, loc.Pending, err
}

func (v *pinFixVersions) ResolveVersionAt(locator string, relative int) (content.VersionLocation, error) {
	for origin, chain := range v.chains {
		start := slices.Index(chain, locator)
		if start < 0 {
			continue
		}
		seq := start + relative
		if relative == -1 {
			seq = len(chain) - 1
		}
		if seq < start || seq >= len(chain) {
			return content.VersionLocation{}, content.ErrNoVersion
		}
		outpoint := chain[seq]
		contentOutpoint := v.content[outpoint]
		if contentOutpoint == "" {
			contentOutpoint = outpoint
		}
		return content.VersionLocation{Origin: origin, Outpoint: outpoint, ContentOutpoint: contentOutpoint, Seq: seq}, nil
	}
	return content.VersionLocation{}, content.ErrNotTracked
}

func pinFixInscribe(t *testing.T, wallet *ordtracktest.Wallet, store *ordtracktest.Store, contentType, body string) string {
	t.Helper()
	tx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription(contentType, []byte(body))})
	store.Add(tx)
	return op(tx, 0)
}

func TestReloadPinWithdrawsNodeScopeBeforeFollowerRuns(t *testing.T) {
	wallet, store := ordtracktest.NewWallet(t), ordtracktest.NewStore()
	asset := pinFixInscribe(t, wallet, store, "text/plain", "new-only")
	origin := pinFixInscribe(t, wallet, store, "text/html", "old")
	latest := pinFixInscribe(t, wallet, store, "text/html", `<a href="/content/`+asset+`">new</a>`)
	versions := &pinFixVersions{chains: map[string][]string{origin: {origin, latest}}, content: map[string]string{}}

	server := content.NewServer("", rawSource{store}, nil, nil)
	index := gateway.NewScopeIndex(gateway.ScopeIndexConfig{Content: server, Versions: versions, Logger: slog.Default()})
	server.SetServePolicy(content.ServeScoped, index)
	view := gateway.NewPinnedVersionView(versions)
	server.SetVersions(view, time.Minute)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /content/{origin}", server.ServeContent)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go index.Run(ctx)
	path := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(path, []byte("domain site.example\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow := gateway.NewAllowlist(path, "", slog.Default())
	policy := gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{}))
	follower := &policyFollower{
		set: followSet(nil, index, nil), allow: allow, policy: policy,
		pins: index.SetPins, versions: view, max: 10, kick: make(chan struct{}, 1),
	}
	follower.domainOrigin = map[string]string{"site.example": origin}
	follower.set([]string{origin})
	allow.SetReloadHook(follower.reload)
	// Deliberately do not run follower.run: Reload itself must close the window.
	waitFor(t, "the newer scope", func() bool { return index.Has(asset) })
	if rec := serve(mux, "/content/"+asset); rec.Code != http.StatusOK {
		t.Fatalf("newer asset before pin = %d %q", rec.Code, rec.Body.String())
	}

	if err := os.WriteFile(path, []byte("domain site.example pin-seq 0\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	if rec := serve(mux, "/content/"+asset); rec.Code != http.StatusNotFound {
		t.Fatalf("newer asset immediately after Reload = %d %q", rec.Code, rec.Body.String())
	}

	waitFor(t, "the pinned origin scope", func() bool { return index.Has(origin) })
	if rec := serve(mux, "/content/"+origin+"?seq=-1"); rec.Code != http.StatusOK || rec.Body.String() != "old" {
		t.Fatalf("pinned node latest = %d %q", rec.Code, rec.Body.String())
	}
	if rec := serve(mux, "/content/"+origin+"?seq=1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "new") {
		t.Fatalf("explicit node history = %d %q", rec.Code, rec.Body.String())
	}

	if err := os.WriteFile(path, []byte("domain site.example pin-seq 9\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	refused := serve(mux, "/content/"+asset+"?seq=-1")
	if refused.Code != http.StatusNotFound || refused.Body.String() != "origin not tracked by this node\n" {
		t.Fatalf("untracked node latest = %d %q", refused.Code, refused.Body.String())
	}
	if rec := serve(mux, "/content/"+origin+"?seq=-1"); rec.Code != refused.Code ||
		!reflect.DeepEqual(rec.Header(), refused.Header()) || rec.Body.String() != refused.Body.String() {
		t.Fatalf("scoped unprovable node latest = %d %v %q, want %d %v %q",
			rec.Code, rec.Header(), rec.Body.String(), refused.Code, refused.Header(), refused.Body.String())
	}
	server.SetServePolicy(content.ServeAll, nil)
	if rec := serve(mux, "/content/"+origin+"?seq=-1"); rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "pinned version unavailable\n" {
		t.Fatalf("all-mode unprovable node latest = %d %q", rec.Code, rec.Body.String())
	}
}

func TestGatewayPinStatusReportsVersionOutpoint(t *testing.T) {
	origin, version, payload := fmt.Sprintf("%064x_0", 1), fmt.Sprintf("%064x_0", 2), fmt.Sprintf("%064x_0", 3)
	path := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(path, []byte("origin "+origin+" pin-outpoint "+version+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow := gateway.NewAllowlist(path, "", slog.Default())
	resolver := gateway.NewResolver(gateway.ResolverConfig{})
	status := gatewayPinStatus(gateway.NewPolicy(allow, resolver), resolver, &pinFixVersions{
		chains: map[string][]string{origin: {origin, version}}, content: map[string]string{version: payload},
	})
	got, state := status(context.Background(), sitesfile.Entry{Kind: "origin", Value: origin, Pin: sitesfile.Pin{Kind: "pin-outpoint", Outpoint: version}})
	if got != version || state != "resolved" {
		t.Fatalf("resolved_outpoint = %q, %q; payload was %q", got, state, payload)
	}
}

func TestGatewaySitePinArgumentOrdersAndUnpin(t *testing.T) {
	for name, args := range map[string][]string{
		"documented": {"site.example", "--seq", "2"},
		"flag-first": {"--seq", "2", "site.example"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root, registration, overlay := filepath.Join(dir, "root.conf"), filepath.Join(dir, "registration.conf"), filepath.Join(dir, "overlay.conf")
			if err := os.WriteFile(root, []byte("domain site.example\n"), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(registration, nil, 0o640); err != nil {
				t.Fatal(err)
			}
			opts, err := parseGatewaySiteFlags("pin", args)
			if err != nil || opts.seq != 2 || fmt.Sprint(opts.posArgs) != "[site.example]" {
				t.Fatalf("parsed = %#v, %v", opts, err)
			}
			_ = captureStdout(t, func() { gatewaySitePin(root, registration, overlay, opts.posArgs, opts.seq, opts.outpoint) })
			raw, err := os.ReadFile(overlay)
			if err != nil || string(raw) != "domain site.example pin-seq 2\n" {
				t.Fatalf("pinned overlay = %q, %v", raw, err)
			}
			unpin, err := parseGatewaySiteFlags("unpin", []string{"site.example"})
			if err != nil || fmt.Sprint(unpin.posArgs) != "[site.example]" {
				t.Fatalf("unpin = %#v, %v", unpin, err)
			}
			_ = captureStdout(t, func() { gatewaySiteUnpin(root, registration, overlay, unpin.posArgs) })
			raw, err = os.ReadFile(overlay)
			if err != nil || string(raw) != "domain site.example\n" {
				t.Fatalf("unpinned overlay = %q, %v", raw, err)
			}
		})
	}
}

func TestGatewaySiteUnpinShadowsBaseFilePin(t *testing.T) {
	dir := t.TempDir()
	root, registration, overlay := filepath.Join(dir, "root.conf"), filepath.Join(dir, "registration.conf"), filepath.Join(dir, "overlay.conf")
	if err := os.WriteFile(root, []byte("domain site.example pin-seq 1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registration, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	_ = captureStdout(t, func() { gatewaySiteUnpin(root, registration, overlay, []string{"site.example"}) })
	raw, err := os.ReadFile(overlay)
	if err != nil || string(raw) != "domain site.example\n" {
		t.Fatalf("overlay = %q, %v", raw, err)
	}
}
