package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

type isolationFailingVersions struct{}

func (isolationFailingVersions) ResolveVersion(string, int) (string, string, bool, error) {
	return "", "", false, errors.New("resolver unavailable")
}

func (isolationFailingVersions) ResolveVersionAt(string, int) (content.VersionLocation, error) {
	return content.VersionLocation{}, errors.New("resolver unavailable")
}

const isolatedTestParent = "content.nodes.example"

func isolatedTestLabel(t *testing.T, outpoint string) string {
	t.Helper()
	label, err := content.EncodeLabel(outpoint)
	if err != nil {
		t.Fatal(err)
	}
	return label
}

func isolatedRequest(srv *Server, method, host, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestContentIsolationNavigationMatrix(t *testing.T) {
	origin := strings.Repeat("1", 64) + "_0"
	version := strings.Repeat("2", 64) + "_3"
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{origin: {origin, version}}, content: map[string]string{}, stable: map[string]bool{},
	}, time.Minute)
	wantPrefix := "https://" + isolatedTestLabel(t, origin) + "." + isolatedTestParent

	for _, tc := range []struct {
		name, method, target, mode, dest string
		redirect                         bool
	}{
		{"plain navigation", "GET", "/content/" + origin, "navigate", "document", true},
		{"path seq", "GET", "/content/" + version + ":0", "navigate", "document", true},
		{"query seq", "GET", "/content/" + version + "?seq=-1&x=1", "navigate", "document", true},
		{"directory", "GET", "/content/" + version + "/assets/a.js?x=1", "navigate", "document", true},
		{"fetch", "GET", "/content/" + origin, "cors", "empty", false},
		{"script", "GET", "/content/" + origin, "no-cors", "script", false},
		{"navigate image", "GET", "/content/" + origin, "navigate", "image", false},
		{"document no mode", "GET", "/content/" + origin, "", "document", false},
		{"missing headers", "GET", "/content/" + origin, "", "", false},
		{"raw", "GET", "/content/" + origin + "?raw", "navigate", "document", false},
		{"head", "HEAD", "/content/" + origin, "navigate", "document", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Sec-Fetch-Mode": tc.mode, "Sec-Fetch-Dest": tc.dest}
			got := isolatedRequest(srv, tc.method, "node.example", tc.target, headers)
			if tc.redirect {
				if got.Code != http.StatusFound || got.Header().Get("Location") != wantPrefix+tc.target {
					t.Fatalf("response = %d location %q, want 302 %q", got.Code, got.Header().Get("Location"), wantPrefix+tc.target)
				}
			} else if strings.HasPrefix(got.Header().Get("Location"), wantPrefix) {
				t.Fatalf("non-navigation redirected to %q", got.Header().Get("Location"))
			}
		})
	}
}

func TestContentIsolationLabelHostServesNodeInPlace(t *testing.T) {
	txid, raw := goldenTx(goldenOrd("text/plain", "isolated bytes"))
	outpoint := txid + "_0"
	hostOrigin := strings.Repeat("9", 64) + "_4"
	srv := contentGoldenNode(t, goldenRaw{txid: raw}, false)
	srv.isolatedHost = isolatedTestParent
	labelHost := isolatedTestLabel(t, hostOrigin) + "." + isolatedTestParent

	main := isolatedRequest(srv, http.MethodGet, "node.example", "/content/"+outpoint, nil)
	label := isolatedRequest(srv, http.MethodGet, strings.ToUpper(labelHost)+":443", "/content/"+outpoint,
		map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	wantLocation := "https://" + isolatedTestLabel(t, outpoint) + "." + isolatedTestParent + "/content/" + outpoint
	if main.Code != http.StatusOK || label.Code != http.StatusFound || label.Header().Get("Location") != wantLocation {
		t.Fatalf("main = %d %q, label = %d to %q, want 302 to %q", main.Code, main.Body.String(), label.Code, label.Header().Get("Location"), wantLocation)
	}
	if status := isolatedRequest(srv, http.MethodGet, labelHost, "/status", nil); status.Code != http.StatusOK {
		t.Fatalf("label /status = %d: %s", status.Code, status.Body.String())
	}
	root := isolatedRequest(srv, http.MethodGet, labelHost, "/", nil)
	if root.Code != http.StatusFound || root.Header().Get("Location") != "/content/"+hostOrigin+":-1/" {
		t.Fatalf("label root = %d to %q", root.Code, root.Header().Get("Location"))
	}
	invalid := isolatedRequest(srv, http.MethodGet, "not-a-label."+isolatedTestParent, "/status", nil)
	if invalid.Code != http.StatusNotFound || invalid.Body.String() != invalidIsolatedHostBody {
		t.Fatalf("invalid label = %d %q", invalid.Code, invalid.Body.String())
	}
}

func TestContentIsolationLabelHostServesDirectoryRoute(t *testing.T) {
	entryTx, entryRaw := goldenTx(goldenOrd("text/html", "<h1>entry</h1>"))
	mapTx, mapRaw := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+entryTx+`_0"}`))
	mapOutpoint := mapTx + "_0"
	srv := contentGoldenNode(t, goldenRaw{entryTx: entryRaw, mapTx: mapRaw}, false)
	srv.isolatedHost = isolatedTestParent
	host := isolatedTestLabel(t, strings.Repeat("d", 64)+"_1") + "." + isolatedTestParent
	got := isolatedRequest(srv, http.MethodGet, host, "/content/"+mapOutpoint+"/", nil)
	if got.Code != http.StatusOK || got.Body.String() != "<h1>entry</h1>" {
		t.Fatalf("directory response = %d %q", got.Code, got.Body.String())
	}
}

func TestContentIsolationSignedPreflightAcrossHosts(t *testing.T) {
	originA := strings.Repeat("a", 64) + "_0"
	originB := strings.Repeat("b", 64) + "_0"
	hostA := isolatedTestLabel(t, originA) + "." + isolatedTestParent
	hostB := isolatedTestLabel(t, originB) + "." + isolatedTestParent
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	for _, tc := range []struct{ origin, host string }{
		{"https://" + hostA, hostB},
		{"https://" + hostA, "node.example"},
	} {
		req := httptest.NewRequest(http.MethodOptions, "/status", nil)
		req.Host = tc.host
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		req.Header.Set("Access-Control-Request-Headers", "X-BSV-Auth-Version, X-BSV-Auth-Signature")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		allowed := strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers"))
		if rec.Code != http.StatusNoContent || !strings.Contains(allowed, "x-bsv-auth-version") || !strings.Contains(allowed, "x-bsv-auth-signature") {
			t.Fatalf("preflight %s -> %s = %d, headers %q", tc.origin, tc.host, rec.Code, allowed)
		}
	}
}

func TestContentIsolationOffIgnoresNavigationHeaders(t *testing.T) {
	txid, raw := goldenTx(goldenOrd("text/plain", "feature off"))
	origin := txid + "_0"
	srv := contentGoldenNode(t, goldenRaw{txid: raw}, false)
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{origin: {origin}}, content: map[string]string{}, stable: map[string]bool{origin: true},
	}, time.Minute)
	for _, target := range []string{
		"/content/" + origin,
		"/content/" + origin + ":0",
		"/content/" + origin + "?seq=0",
		"/content/" + origin + "/missing",
	} {
		plain := isolatedRequest(srv, http.MethodGet, "node.example", target, nil)
		navigation := isolatedRequest(srv, http.MethodGet, "node.example", target,
			map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
		if plain.Code != navigation.Code || plain.Body.String() != navigation.Body.String() || !reflect.DeepEqual(plain.Header(), navigation.Header()) {
			t.Fatalf("feature-off %s changed: plain=%d %q %#v, navigation=%d %q %#v", target,
				plain.Code, plain.Body.String(), plain.Header(), navigation.Code, navigation.Body.String(), navigation.Header())
		}
	}
}

func TestContentIsolationNavigationFallsBackToRequestedOutpoint(t *testing.T) {
	outpoint := strings.Repeat("3", 64) + "_2"
	for _, tc := range []struct {
		name string
		wire func(*Server)
	}{
		{"untracked origin", func(s *Server) {
			s.ContentServer().SetVersions(goldenVersions{versions: map[string][]string{}, content: map[string]string{}, stable: map[string]bool{}}, time.Minute)
		}},
		{"resolver failure", func(s *Server) { s.ContentServer().SetVersions(isolationFailingVersions{}, time.Minute) }},
		{"resolver unavailable", func(s *Server) { s.contentServer = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			srv.isolatedHost = isolatedTestParent
			tc.wire(srv)
			got := isolatedRequest(srv, http.MethodGet, "node.example", "/content/"+outpoint,
				map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
			want := "https://" + isolatedTestLabel(t, outpoint) + "." + isolatedTestParent + "/content/" + outpoint
			if got.Code != http.StatusFound || got.Header().Get("Location") != want {
				t.Fatalf("response = %d to %q, want %q", got.Code, got.Header().Get("Location"), want)
			}
		})
	}
}
