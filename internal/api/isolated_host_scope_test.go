package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

func TestContentIsolationLabelHostRedirectsForeignDocuments(t *testing.T) {
	foreign, later, srv := isolatedScopeForeignServer(t)
	hostOrigin := strings.Repeat("a", 64) + "_1"
	host := isolatedTestLabel(t, hostOrigin) + "." + isolatedTestParent
	wantPrefix := "https://" + isolatedTestLabel(t, foreign) + "." + isolatedTestParent

	for _, target := range []string{
		"/content/" + foreign,
		"/content/" + later + ":0?x=1",
		"/content/" + later + "?seq=0&raw",
		"/content/" + foreign + "/asset.js?raw",
	} {
		for _, headers := range []map[string]string{
			{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
			{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"},
			{"Sec-Fetch-Mode": "nested-navigate", "Sec-Fetch-Dest": "iframe"},
			{"Sec-Fetch-Dest": "frame"},
			{"Sec-Fetch-Dest": "embed"},
			{"Sec-Fetch-Dest": "object"},
			{"Sec-Fetch-Dest": "fencedframe"},
		} {
			got := isolatedRequest(srv, http.MethodGet, host, target, headers)
			if got.Code != http.StatusFound || got.Header().Get("Location") != wantPrefix+target {
				t.Fatalf("%s %#v = %d to %q, want 302 to %q", target, headers, got.Code, got.Header().Get("Location"), wantPrefix+target)
			}
		}
	}
}

func TestContentIsolationLabelHostSandboxesForeignNonDocuments(t *testing.T) {
	foreign, _, srv := isolatedScopeForeignServer(t)
	host := isolatedTestLabel(t, strings.Repeat("b", 64)+"_2") + "." + isolatedTestParent
	target := "/content/" + foreign

	for _, tc := range []struct {
		name, method string
		headers      map[string]string
	}{
		{"script", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "script"}},
		{"style", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "style"}},
		{"image", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "image"}},
		{"font", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "font"}},
		{"worker", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "worker"}},
		{"audio", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "audio"}},
		{"video", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "video"}},
		{"manifest", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "manifest"}},
		{"empty cors", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}},
		{"no metadata", http.MethodGet, nil},
		{"head", http.MethodHead, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := isolatedRequest(srv, tc.method, "node.example", target, tc.headers)
			label := isolatedRequest(srv, tc.method, host, target, tc.headers)
			if label.Code != http.StatusOK || label.Body.String() != main.Body.String() {
				t.Fatalf("main = %d %q, label = %d %q", main.Code, main.Body.String(), label.Code, label.Body.String())
			}
			if got := label.Header().Get("Content-Security-Policy"); got != "sandbox" {
				t.Fatalf("Content-Security-Policy = %q, want sandbox", got)
			}
		})
	}
}

func TestContentIsolationLabelHostKeepsOwnContentInPlace(t *testing.T) {
	basicTx, basicRaw := goldenTx(goldenOrd("text/plain", "own bytes"))
	entryTx, entryRaw := goldenTx(goldenOrd("text/html", "<h1>entry</h1>"))
	originTx, originRaw := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+entryTx+`_0"}`))
	laterTx, laterRaw := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+entryTx+`_0"}`))
	origin, later := originTx+"_0", laterTx+"_0"
	srv := contentGoldenNode(t, goldenRaw{basicTx: basicRaw, entryTx: entryRaw, originTx: originRaw, laterTx: laterRaw}, false)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{origin: {origin, later}}, content: map[string]string{}, stable: map[string]bool{},
	}, time.Minute)
	for _, tc := range []struct{ hostOrigin, target string }{
		{basicTx + "_0", "/content/" + basicTx + "_0"},
		{origin, "/content/" + origin + ":-1/"},
		{origin, "/content/" + origin + "/index.html"},
		{origin, "/content/" + later + "?raw"},
	} {
		host := isolatedTestLabel(t, tc.hostOrigin) + "." + isolatedTestParent
		for _, headers := range []map[string]string{
			{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
			{"Sec-Fetch-Dest": "script"},
		} {
			got := isolatedRequest(srv, http.MethodGet, host, tc.target, headers)
			if got.Code != http.StatusOK {
				t.Fatalf("%s %#v = %d: %q", tc.target, headers, got.Code, got.Body.String())
			}
			if got.Header().Get("Content-Security-Policy") != "" {
				t.Fatalf("%s unexpectedly sandboxed", tc.target)
			}
		}
	}
}

func TestContentIsolationLabelHostSetsOriginAgentCluster(t *testing.T) {
	foreign, _, srv := isolatedScopeForeignServer(t)
	host := isolatedTestLabel(t, strings.Repeat("c", 64)+"_3") + "." + isolatedTestParent
	for _, target := range []string{"/status", "/content/" + foreign} {
		if got := isolatedRequest(srv, http.MethodGet, host, target, nil).Header().Get("Origin-Agent-Cluster"); got != "?1" {
			t.Fatalf("label %s Origin-Agent-Cluster = %q, want ?1", target, got)
		}
	}
	for _, target := range []string{"/status", "/content/" + foreign} {
		if got := isolatedRequest(srv, http.MethodGet, "node.example", target, nil).Header().Get("Origin-Agent-Cluster"); got != "" {
			t.Fatalf("main %s Origin-Agent-Cluster = %q, want absent", target, got)
		}
	}
}

func TestContentIsolationLabelHostUsesRecordedOriginLookup(t *testing.T) {
	foreign := strings.Repeat("d", 64) + "_0"
	trackedOrigin := strings.Repeat("e", 64) + "_1"
	hostOrigin := strings.Repeat("f", 64) + "_2"
	resolver := &recordedOriginOnly{origin: trackedOrigin}
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(resolver, time.Minute)
	host := isolatedTestLabel(t, hostOrigin) + "." + isolatedTestParent
	want := "https://" + isolatedTestLabel(t, trackedOrigin) + "." + isolatedTestParent + "/content/" + foreign

	got := isolatedRequest(srv, http.MethodGet, host, "/content/"+foreign,
		map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	if got.Code != http.StatusFound || got.Header().Get("Location") != want {
		t.Fatalf("response = %d to %q, want 302 to %q", got.Code, got.Header().Get("Location"), want)
	}
	if resolver.resolveVersionAtCalls != 0 || resolver.recordedOriginCalls != 1 {
		t.Fatalf("lookups = recorded %d, version %d; want recorded 1 and version 0", resolver.recordedOriginCalls, resolver.resolveVersionAtCalls)
	}
}

func TestContentIsolationLabelHostFailsClosedForRecordedOriginErrors(t *testing.T) {
	locator := strings.Repeat("1", 64) + "_0"
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(recordedOriginError{err: errors.New("leveldb: read failed")}, time.Minute)
	host := isolatedTestLabel(t, locator) + "." + isolatedTestParent

	for name, headers := range map[string]map[string]string{
		"document":    {"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
		"subresource": {"Sec-Fetch-Dest": "script"},
	} {
		t.Run(name, func(t *testing.T) {
			got := isolatedRequest(srv, http.MethodGet, host, "/content/"+locator, headers)
			if got.Code == http.StatusFound {
				t.Fatalf("response redirected to %q", got.Header().Get("Location"))
			}
			if csp := got.Header().Get("Content-Security-Policy"); csp != "sandbox" {
				t.Fatalf("Content-Security-Policy = %q, want sandbox", csp)
			}
		})
	}
}

func TestContentIsolationLabelHostKeepsNotTrackedFallback(t *testing.T) {
	locator := strings.Repeat("2", 64) + "_0"
	resolver := recordedOriginError{err: content.ErrNotTracked}
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(resolver, time.Minute)
	ownHost := isolatedTestLabel(t, locator) + "." + isolatedTestParent

	own := isolatedRequest(srv, http.MethodGet, ownHost, "/content/"+locator,
		map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	if own.Code == http.StatusFound || own.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("own response = %d with CSP %q, want in place without sandbox", own.Code, own.Header().Get("Content-Security-Policy"))
	}

	foreignHost := isolatedTestLabel(t, strings.Repeat("3", 64)+"_0") + "." + isolatedTestParent
	redirect := isolatedRequest(srv, http.MethodGet, foreignHost, "/content/"+locator,
		map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	want := "https://" + isolatedTestLabel(t, locator) + "." + isolatedTestParent + "/content/" + locator
	if redirect.Code != http.StatusFound || redirect.Header().Get("Location") != want {
		t.Fatalf("document = %d to %q, want 302 to %q", redirect.Code, redirect.Header().Get("Location"), want)
	}

	subresource := isolatedRequest(srv, http.MethodGet, foreignHost, "/content/"+locator,
		map[string]string{"Sec-Fetch-Dest": "script"})
	if csp := subresource.Header().Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("subresource Content-Security-Policy = %q, want sandbox", csp)
	}
}

func TestContentIsolationLabelHostFailsClosedForFallbackErrors(t *testing.T) {
	locator := strings.Repeat("4", 64) + "_0"
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(isolationFailingVersions{}, time.Minute)
	host := isolatedTestLabel(t, locator) + "." + isolatedTestParent

	for name, headers := range map[string]map[string]string{
		"document":    {"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
		"subresource": {"Sec-Fetch-Dest": "script"},
	} {
		t.Run(name, func(t *testing.T) {
			got := isolatedRequest(srv, http.MethodGet, host, "/content/"+locator, headers)
			if got.Code == http.StatusFound {
				t.Fatalf("response redirected to %q", got.Header().Get("Location"))
			}
			if csp := got.Header().Get("Content-Security-Policy"); csp != "sandbox" {
				t.Fatalf("Content-Security-Policy = %q, want sandbox", csp)
			}
		})
	}
}

func TestContentIsolationInvalidLabelSetsOriginAgentCluster(t *testing.T) {
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	got := isolatedRequest(srv, http.MethodGet, "invalid."+isolatedTestParent, "/status", nil)
	if got.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", got.Code)
	}
	if cluster := got.Header().Get("Origin-Agent-Cluster"); cluster != "?1" {
		t.Fatalf("Origin-Agent-Cluster = %q, want ?1", cluster)
	}
}

func isolatedScopeForeignServer(t *testing.T) (foreign, later string, srv *Server) {
	t.Helper()
	foreignTx, foreignRaw := goldenTx(goldenOrd("text/plain", "foreign bytes"))
	laterTx, laterRaw := goldenTx(goldenOrd("text/plain", "later bytes"))
	foreign, later = foreignTx+"_0", laterTx+"_0"
	srv = contentGoldenNode(t, goldenRaw{foreignTx: foreignRaw, laterTx: laterRaw}, false)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{foreign: {foreign, later}}, content: map[string]string{}, stable: map[string]bool{},
	}, time.Minute)
	return foreign, later, srv
}

type recordedOriginOnly struct {
	origin                                     string
	recordedOriginCalls, resolveVersionAtCalls int
}

type recordedOriginError struct{ err error }

func (r recordedOriginError) ResolveVersion(string, int) (string, string, bool, error) {
	return "", "", false, r.err
}

func (r recordedOriginError) ResolveVersionAt(string, int) (content.VersionLocation, error) {
	return content.VersionLocation{}, r.err
}

func (r recordedOriginError) RecordedOrigin(string) (string, error) {
	return "", r.err
}

func (r *recordedOriginOnly) ResolveVersion(string, int) (string, string, bool, error) {
	return "", "", false, errors.New("unexpected version lookup")
}

func (r *recordedOriginOnly) ResolveVersionAt(string, int) (content.VersionLocation, error) {
	r.resolveVersionAtCalls++
	return content.VersionLocation{}, errors.New("unexpected version lookup")
}

func (r *recordedOriginOnly) RecordedOrigin(string) (string, error) {
	r.recordedOriginCalls++
	return r.origin, nil
}
