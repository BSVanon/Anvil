package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// heldSource is the content server's P2P fetch over a test store, counted,
// and held until release closes held.
type heldSource struct {
	s     *ordtracktest.Store
	held  chan struct{}
	calls atomic.Int64
}

func (h *heldSource) FetchRawTx(txid string) (string, error) {
	h.calls.Add(1)
	<-h.held
	return rawSource{h.s}.FetchRawTx(txid)
}

// contentNode is a standard node's API over a test store and a tx folder,
// with no outside source, set to serve = "scoped".
type contentNode struct {
	t     *testing.T
	w     *ordtracktest.Wallet
	store *ordtracktest.Store
	src   *heldSource
	srv   *api.Server
	dir   string
	cfg   *config.Config
}

func newContentNode(t *testing.T) *contentNode {
	t.Helper()
	hs, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hs.Close() })
	none := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(none.Close)
	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: none.URL}, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	n := &contentNode{t: t, w: ordtracktest.NewWallet(t), store: ordtracktest.NewStore(), dir: t.TempDir()}
	n.src = &heldSource{s: n.store, held: make(chan struct{})}
	n.srv = api.NewServer(api.ServerConfig{
		HeaderStore: hs, Logger: quietLogger, P2PTxSource: n.src, Providers: providers,
		TxFolder: txsource.NewFolderSource(n.dir, 1<<20, quietLogger),
	})
	n.cfg = &config.Config{}
	n.cfg.Content.Serve = config.ContentServeScoped
	n.cfg.Content.TxFolder = n.dir
	return n
}

func (n *contentNode) release() { close(n.src.held) }

// inscribe adds a transaction whose output 0 inscribes body.
func (n *contentNode) inscribe(contentType, body string) string {
	tx := n.w.Fund(ordtracktest.Out{Sats: 1, Script: n.w.Inscription(contentType, []byte(body))})
	n.store.Add(tx)
	return op(tx, 0)
}

// folderTx writes, to the tx folder only, a transaction whose output 0 is
// a plain lock and whose output 1 inscribes body.
func (n *contentNode) folderTx(body string) string {
	tx := n.w.Fund(ordtracktest.Out{Sats: 1}, ordtracktest.Out{Sats: 1, Script: n.w.Inscription("text/plain", []byte(body))})
	if err := os.WriteFile(filepath.Join(n.dir, tx.TxID().String()+".tx"), tx.Bytes(), 0o600); err != nil {
		n.t.Fatal(err)
	}
	return tx.TxID().String()
}

func serve(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// contentStatus is /status's or /stats' "content" field, nil when absent.
func contentStatus(t *testing.T, h http.Handler, path string) map[string]interface{} {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(serve(h, path).Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	raw, ok := out["content"]
	if !ok {
		return nil
	}
	var st map[string]interface{}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func sameAnswer(t *testing.T, what string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
		t.Fatalf("%s: %d %v %q, want %d %v %q", what, got.Code, got.Header(), got.Body.String(), want.Code, want.Header(), want.Body.String())
	}
}

// The public-node example: serve = "scoped", the node's own app in
// allow_origins, and a tx folder. While the index warms, nothing it has
// not indexed is served; once warm, the app and the six files its page
// references are, and so is the folder's transaction; anything else gets,
// byte for byte, the route's not-found answer; and a burst of requests for
// random outpoints fetches nothing and starts no scan.
func TestScopedNodeServesItsAppAndNothingElse(t *testing.T) {
	n := newContentNode(t)
	files := make([]string, 6)
	page := "<html>"
	for i := range files {
		files[i] = n.inscribe("text/javascript", fmt.Sprintf("file %d", i))
		page += `<script src="/content/` + files[i] + `"></script>`
	}
	app := n.inscribe("text/html", page+"</html>")
	stray := n.inscribe("text/plain", "referenced by nothing")
	folder := n.folderTx("from the folder")
	n.cfg.Content.AllowOrigins = []string{app}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	index := wireContentServe(ctx, n.cfg, n.srv, quietLogger, nil)
	h := n.srv.Handler()

	st := contentStatus(t, h, "/status")
	if st["serve"] != "scoped" || st["index"] != "warming" || st["origins"] != 1.0 || st["origins_scanned"] != 0.0 {
		t.Fatalf("warming status %v", st)
	}
	if rec := serve(h, "/content/"+files[0]); rec.Code != http.StatusNotFound {
		t.Fatalf("a file before the index is warm: %d", rec.Code)
	}
	n.release()
	waitFor(t, "the index to warm", func() bool { return contentStatus(t, h, "/status")["index"] == "ready" })

	if rec := serve(h, "/content/"+app); rec.Code != http.StatusOK || rec.Body.String() != page+"</html>" {
		t.Fatalf("app: %d %q", rec.Code, rec.Body.String())
	}
	for i, f := range files {
		if rec := serve(h, "/content/"+f); rec.Code != http.StatusOK || rec.Body.String() != fmt.Sprintf("file %d", i) {
			t.Fatalf("file %d: %d %q", i, rec.Code, rec.Body.String())
		}
	}
	if rec := serve(h, "/content/"+folder+"_1"); rec.Code != http.StatusOK || rec.Body.String() != "from the folder" {
		t.Fatalf("folder tx: %d %q", rec.Code, rec.Body.String())
	}
	notFound := serve(h, "/content/"+folder+"_0") // in scope, no inscription there
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("folder output 0: %d", notFound.Code)
	}
	sameAnswer(t, "unreferenced outpoint", serve(h, "/content/"+stray), notFound)

	fetches, scans := n.src.calls.Load(), index.Scans()
	for i := 0; i < 2000; i++ {
		if rec := serve(h, fmt.Sprintf("/content/%064x_%d", i+1, i%4)); rec.Code != http.StatusNotFound {
			t.Fatalf("random outpoint %d: %d", i, rec.Code)
		}
	}
	if n.src.calls.Load() != fetches || index.Scans() != scans {
		t.Fatalf("the burst caused %d fetches and %d scans", n.src.calls.Load()-fetches, index.Scans()-scans)
	}
	st = contentStatus(t, h, "/stats")
	if st["refused"] != 2002.0 || st["origins_scanned"] != 1.0 || st["outpoints"] != 7.0 || st["outpoints_cap"] == nil {
		t.Fatalf("stats %v", st)
	}
}

// A tracked origin's versions are served in scoped mode from the moment
// the node tracks them, ?seq=-1 included, while other content is not.
func TestScopedNodeServesATrackedOriginsVersions(t *testing.T) {
	n := newTrackingNode(t)
	origin, other := n.mint("v0"), n.mint("other")
	n.cfg.Content.TrackOrigins = []string{op(origin, 0)}
	n.cfg.Content.Serve = config.ContentServeScoped
	tr, _ := n.start()
	waitFor(t, "the origin to be confirmed", tr.Active)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	index := wireContentServe(ctx, n.cfg, n.srv, quietLogger, tr)
	waitFor(t, "the index to warm", func() bool { return index.Status().Warm })
	h := n.srv.Handler()
	seq := "/content/" + op(origin, 0) + "?seq="
	for path, body := range map[string]string{seq + "-1": "v0", seq + "0": "v0", "/content/" + op(origin, 0): "v0"} {
		if rec := serve(h, path); rec.Code != http.StatusOK || rec.Body.String() != body {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Body.String())
		}
	}
	if rec := serve(h, "/content/"+op(other, 0)); rec.Code != http.StatusNotFound {
		t.Fatalf("untracked: %d", rec.Code)
	}
	if rec := serve(h, "/content/"+op(other, 0)+"?seq=-1"); rec.Code != http.StatusNotFound || rec.Body.String() != content.ErrNotTracked.Error()+"\n" {
		t.Fatalf("untracked ?seq=-1: %d %q", rec.Code, rec.Body.String())
	}

	v1 := n.move(origin, 0, n.inscribed("v1"))
	if rec := n.do(http.MethodPost, "/broadcast", ordtracktest.AtomicBEEF(t, v1), map[string]string{"Content-Type": "application/octet-stream"}); rec.Code != http.StatusOK {
		t.Fatalf("tip update: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{seq + "-1", seq + "1", "/content/" + op(v1, 0) + ":0"} {
		if rec := serve(h, path); rec.Code != http.StatusOK || rec.Body.String() != "v1" {
			t.Fatalf("new version %s: %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

// The gateway example: serve = "scoped" on a gateway serves its sites'
// scope on the API host too, from the sites file's origins, and nothing
// else.
func TestScopedGatewayServesItsSitesOnTheAPIHost(t *testing.T) {
	n := newTrackingNode(t)
	file := n.mint("file")
	html := n.w.Spend(n.t, []ordtracktest.In{{Tx: n.fund(100_000)}},
		ordtracktest.Out{Sats: 1, Script: n.w.Inscription("text/html", []byte(`<img src="/content/`+op(file, 0)+`">`))},
		ordtracktest.Out{Sats: 90_000})
	n.chain.Mine(html)
	n.store.Add(html)
	unlisted := n.mint("unlisted")
	n.cfg.Gateway.Enabled = true
	n.cfg.Gateway.APIHost = "localhost"
	n.cfg.Gateway.ContentScope = "site"
	n.cfg.Gateway.HTTPSListen, n.cfg.Gateway.HTTPListen = "127.0.0.1:0", "127.0.0.1:0"
	n.cfg.Gateway.SitesFile = filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(n.cfg.Gateway.SitesFile, []byte("origin "+op(html, 0)+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	n.cfg.Content.Serve = config.ContentServeScoped
	tr, _ := n.start()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	index := wireContentServe(ctx, n.cfg, n.srv, quietLogger, tr)
	h := gatewayHandler(ctx, n.cfg, n.srv, quietLogger, tr, index, nil)
	waitFor(t, "the site's file on the API host", func() bool { return serve(h, "/content/"+op(file, 0)).Code == http.StatusOK })
	for _, path := range []string{"/content/" + op(html, 0), "/content/" + op(html, 0) + "?seq=-1"} {
		if rec := serve(h, path); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), op(file, 0)) {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Body.String())
		}
	}
	if rec := serve(h, "/content/"+op(unlisted, 0)); rec.Code != http.StatusNotFound {
		t.Fatalf("unlisted: %d", rec.Code)
	}
}

// A sites file reload, through the gateway's policy follower, adds the new
// sites' scope to the index and removes the old ones'; allow_origins stay.
func TestSitesReloadMovesTheScopedIndex(t *testing.T) {
	n := newContentNode(t)
	n.release()
	a, b, kept := n.inscribe("text/plain", "a"), n.inscribe("text/plain", "b"), n.inscribe("text/plain", "kept")
	index := gateway.NewScopeIndex(gateway.ScopeIndexConfig{Content: n.srv.ContentServer(), Logger: quietLogger})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go index.Run(ctx)
	path := filepath.Join(t.TempDir(), "sites.conf")
	allow := gateway.NewAllowlist(path, "", quietLogger)
	f := &policyFollower{
		set: followSet(nil, index, []string{kept}), allow: allow,
		policy: gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{})), max: 10,
	}
	start := time.Now()
	for i, step := range []struct{ site, in, out string }{{a, a, b}, {b, b, a}} {
		if err := os.WriteFile(path, []byte("origin "+step.site+"\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		at := start.Add(-time.Duration(10-i) * time.Minute) // a new mtime for each edit
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		allow.Reload()
		if !f.step(ctx, start.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("step %d did not read the policy", i)
		}
		waitFor(t, "the reloaded scope", func() bool { return index.Has(step.in) && !index.Has(step.out) && index.Has(kept) })
	}
}

// "all", and a config built without config.Load (serve ""), install and
// start nothing: no status field, allow_origins ignored.
func TestContentServeAllInstallsNothing(t *testing.T) {
	for _, mode := range []string{"", config.ContentServeAll} {
		srv := newTestAPIServer(t)
		cfg := &config.Config{}
		cfg.Content.Serve = mode
		cfg.Content.AllowOrigins = []string{fmt.Sprintf("%064x_0", 1)}
		if index := wireContentServe(context.Background(), cfg, srv, quietLogger, nil); index != nil {
			t.Fatalf("%q: an index was started", mode)
		}
		if st := srv.ContentServer().ServeStatus(); st != nil {
			t.Fatalf("%q: a policy was installed: %v", mode, st)
		}
		for _, path := range []string{"/status", "/stats"} {
			if st := contentStatus(t, srv.Handler(), path); st != nil {
				t.Fatalf("%q: %s has a content field: %v", mode, path, st)
			}
		}
	}
}

// "off", and a value config.Load refuses, serve no content at all, fetch
// nothing, and say so in /status.
func TestContentServeOffAndUnknownServeNothing(t *testing.T) {
	for _, mode := range []string{config.ContentServeOff, "everything"} {
		n := newContentNode(t)
		n.release()
		app := n.inscribe("text/plain", "app")
		n.cfg.Content.Serve = mode
		n.cfg.Content.AllowOrigins = []string{app}
		if index := wireContentServe(context.Background(), n.cfg, n.srv, quietLogger, nil); index != nil {
			t.Fatalf("%q: an index was started", mode)
		}
		h := n.srv.Handler()
		for _, path := range []string{"/content/" + app, "/content/" + app + "?seq=-1", "/content/" + app + ":0"} {
			if rec := serve(h, path); rec.Code != http.StatusNotFound {
				t.Fatalf("%q: %s: %d", mode, path, rec.Code)
			}
		}
		if st := contentStatus(t, h, "/status"); st["serve"] != "off" || st["refused"] != 3.0 || len(st) != 2 {
			t.Fatalf("%q: status %v", mode, st)
		}
		if n.src.calls.Load() != 0 {
			t.Fatalf("%q: fetched %d times", mode, n.src.calls.Load())
		}
	}
}

// TestContentScopeAnyWarning is contentScopeAnyWarning's table test: a
// gateway site with content_scope = "any" overrides a narrowed [content]
// serve, and the warning fires only when all three are true at once —
// serve is actually narrowed, content_scope is "any", and there is at
// least one site to name.
func TestContentScopeAnyWarning(t *testing.T) {
	site := []sitesfile.Entry{{Kind: "domain", Value: "example.com"}}
	cases := []struct {
		name         string
		serve        string
		contentScope string
		entries      []sitesfile.Entry
		wantEmpty    bool
		wantContains []string
	}{
		{name: "unfinalized default serve (empty) never warns", serve: "", contentScope: "any", entries: site, wantEmpty: true},
		{name: "serve all never warns", serve: config.ContentServeAll, contentScope: "any", entries: site, wantEmpty: true},
		{name: "scoped with content_scope site does not warn", serve: config.ContentServeScoped, contentScope: "site", entries: site, wantEmpty: true},
		{name: "scoped with content_scope empty (default) does not warn", serve: config.ContentServeScoped, contentScope: "", entries: site, wantEmpty: true},
		{name: "scoped with content_scope any but no sites does not warn", serve: config.ContentServeScoped, contentScope: "any", entries: nil, wantEmpty: true},
		{
			name:  "scoped with content_scope any and a site warns, naming it",
			serve: config.ContentServeScoped, contentScope: "any", entries: site,
			wantContains: []string{`serve="scoped"`, `content_scope="any"`, "example.com"},
		},
		{
			name:  "off with content_scope any and a site warns too",
			serve: config.ContentServeOff, contentScope: "any", entries: site,
			wantContains: []string{`serve="off"`, `content_scope="any"`, "example.com"},
		},
		{
			name:  "every site is named",
			serve: config.ContentServeOff, contentScope: "any",
			entries:      []sitesfile.Entry{{Kind: "domain", Value: "a.example"}, {Kind: "origin", Value: "deadbeef_0"}},
			wantContains: []string{"a.example", "deadbeef_0"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := contentScopeAnyWarning(c.serve, c.contentScope, c.entries)
			if c.wantEmpty {
				if got != "" {
					t.Fatalf("got %q, want empty", got)
				}
				return
			}
			for _, want := range c.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("got %q, want it to contain %q", got, want)
				}
			}
		})
	}
}
