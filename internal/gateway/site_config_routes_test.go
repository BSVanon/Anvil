package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const configTestHost = "site.example.org"

const configTestJSON = `{"v":1,"fallback":[
	{"prefix":"claim/","file":"index.html"},{"prefix":"claim/special/","file":"exact"},
	{"prefix":"@","file":"index.html"},{"prefix":"exact","file":"index.html"},
	{"prefix":"about","file":"index.html"},{"prefix":"_","file":"index.html"},
	{"prefix":".","file":"index.html"},{"prefix":"content","file":"index.html"}
],"headers":{
	"content-security-policy":"default-src 'none'",
	"strict-transport-security":"max-age=31536000; includeSubDomains",
	"referrer-policy":"no-referrer",
	"permissions-policy":"camera=()"
}}`

var configTestHeaders = map[string]string{
	"Content-Security-Policy":   "default-src 'none'",
	"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
	"Referrer-Policy":           "no-referrer",
	"Permissions-Policy":        "camera=()",
}

type configSiteFixture struct {
	*siteMapFixture
	config string
}

func newConfigSiteFixture() *configSiteFixture {
	f := &configSiteFixture{siteMapFixture: newSiteMapFixture(), config: testOutpoint(1209, 0)}
	f.setMap(true, true)
	f.g.set(f.config, configTestJSON)
	f.g.setContentType(f.config, "text/plain")
	return f
}

func (f *configSiteFixture) setMap(index, custom404 bool) {
	pairs := []string{
		siteMapPair(siteConfigMapKey, f.config),
		siteMapPair("about/index.html", f.about),
		siteMapPair("assets/site.css", f.css),
		siteMapPair("claim/exact", f.exact),
		siteMapPair("exact", f.exact),
		siteMapPair("exact/index.html", f.exactIndex),
	}
	if index {
		pairs = append(pairs, siteMapPair("index.html", f.index))
	}
	if custom404 {
		pairs = append(pairs, siteMapPair("404.html", f.notFound))
	}
	f.g.set(f.mapOut, string(siteMapJSON(pairs...)))
}

func (f *configSiteFixture) handler(t *testing.T, entries string, change func(*SiteHandlerConfig)) *SiteHandler {
	t.Helper()
	policy, _, _ := newTestPolicy(t, entries+"\n", &fakeTXTLookup{records: []string{"ordfs=" + f.origin}})
	cfg := SiteHandlerConfig{
		Policy: policy, Content: f.g, Versions: f.v, ContentScope: "any", RateBurst: 100,
		RootMaxAge: 30 * time.Second, SiteConfig: true, SiteConfigInventory: &Inventory{},
	}
	if change != nil {
		change(&cfg)
	}
	return NewSiteHandler(cfg)
}

func configRequest(handler http.Handler, host, path, etag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "https://"+host+path, nil)
	r.Header.Set("Origin", "https://client.example")
	if etag != "" {
		r.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func requireConfigHeaders(t *testing.T, header http.Header, configured, tls bool) {
	t.Helper()
	for name, value := range configTestHeaders {
		want := value
		if !configured || name == siteConfigHSTS && !tls {
			want = ""
		}
		if got := header.Get(name); got != want || want == "" && len(header.Values(name)) != 0 {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestGatewaySiteConfigFallback(t *testing.T) {
	f := newConfigSiteFixture()
	sh := f.handler(t, "domain "+configTestHost, nil)
	for _, tc := range []struct{ path, body, outpoint string }{
		{"/claim/abc", "<h1>home</h1>", f.index},
		{"/@alice", "<h1>home</h1>", f.index},
		{"/claim/special/name", "exact wins", f.exact},
		{"/claim/exact", "exact wins", f.exact},
		{"/claim/abc/", "<h1>home</h1>", f.index},
		{"/claim/abc?seq=1", "<h1>home</h1>", f.index},
		{"/claim/abc?x=%2F", "<h1>home</h1>", f.index},
		{"/claim%2Fabc", "<h1>home</h1>", f.index},
		{"/exact/", "wrong index", f.exactIndex},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got := configRequest(sh, configTestHost, tc.path, "")
			if got.Code != 200 || got.Body.String() != tc.body || got.Header().Get(outpointHeader) != tc.outpoint ||
				got.Header().Get("ETag") != `"`+tc.outpoint+`"` || got.Header().Get("Cache-Control") != "public, max-age=30" {
				t.Fatalf("response = %d %v %q", got.Code, got.Header(), got.Body)
			}
		})
	}
	got := configRequest(sh, configTestHost, "/about", "")
	if got.Code != 301 || got.Header().Get("Location") != "/about/" {
		t.Fatalf("folder redirect = %d %v", got.Code, got.Header())
	}
}

func TestGatewaySiteConfigMiss(t *testing.T) {
	f := newConfigSiteFixture()
	sh := f.handler(t, "domain "+configTestHost, nil)
	if got := configRequest(sh, configTestHost, "/claim/match", ""); got.Code != 200 {
		t.Fatalf("control path = %d, want fallback 200", got.Code)
	}
	for _, path := range []string{"/missing", "/_anvil/missing", "/.well-known/missing", "/content", "/content/missing"} {
		t.Run(path, func(t *testing.T) {
			got := configRequest(sh, configTestHost, path, "")
			want := "custom missing"
			if strings.HasPrefix(path, "/content/") {
				want = "404 page not found\n"
			}
			if got.Code != 404 || got.Body.String() != want {
				t.Fatalf("response = %d %q, want 404 %q", got.Code, got.Body, want)
			}
		})
	}
	f.setMap(false, false)
	f.g.set(f.config, `{"v":1,"fallback":[{"prefix":"i","file":"exact"}]}`)
	sh = f.handler(t, "domain "+configTestHost, nil)
	for _, path := range []string{"/", "/miss"} {
		if got := configRequest(sh, configTestHost, path, ""); got.Code != 404 || got.Body.String() != "404 page not found\n" {
			t.Fatalf("%s = %d %q", path, got.Code, got.Body)
		}
	}
}

func TestGatewaySiteConfigHeaders(t *testing.T) {
	for _, custom404 := range []bool{true, false} {
		f := newConfigSiteFixture()
		f.setMap(true, custom404)
		sh := f.handler(t, "domain "+configTestHost, nil)
		entry404 := ""
		if custom404 {
			entry404 = f.notFound
		}
		for _, tc := range []struct {
			path, entry, location string
			status                int
		}{
			{"/exact", f.exact, "", 200},
			{"/claim/miss", f.index, "", 200},
			{"/miss", entry404, "", 404},
			{"/about?", "", "/about/?", 301},
			{"/about?q=%2F%3F&x=1&x=2", "", "/about/?q=%2F%3F&x=1&x=2", 301},
		} {
			t.Run(tc.path, func(t *testing.T) {
				got := configRequest(sh, configTestHost, tc.path, "")
				if got.Code != tc.status || got.Header().Get("Location") != tc.location {
					t.Fatalf("response = %d %v", got.Code, got.Header())
				}
				requireConfigHeaders(t, got.Result().Header, true, true)
				if tc.status >= 400 {
					requireNoMapIDs(t, got)
				} else {
					requireMapHeaders(t, got, f.siteMapFixture)
				}
				if tc.entry != "" {
					etag := `"` + tc.entry + `"`
					if tc.status == 200 && got.Header().Get("ETag") != etag {
						t.Fatalf("ETag = %q, want %q", got.Header().Get("ETag"), etag)
					}
					got = configRequest(sh, configTestHost, tc.path, etag)
					if got.Code != 304 || got.Body.Len() != 0 {
						t.Fatalf("conditional response = %d %q", got.Code, got.Body)
					}
					requireConfigHeaders(t, got.Result().Header, true, true)
					requireMapHeaders(t, got, f.siteMapFixture)
				}
			})
		}
		plain := requestSite(sh, "/exact", http.Header{"X-Forwarded-Proto": {"https"}})
		requireConfigHeaders(t, plain.Result().Header, true, false)
	}
}

func TestGatewaySiteConfigExcludedResponses(t *testing.T) {
	for _, name := range []string{"content", "root seq", "rate limited", "invalid map", "map error",
		"map error 304", "non-map", "non-map 304", "entry fetch error", "HTTP redirect"} {
		t.Run(name, func(t *testing.T) {
			f := newConfigSiteFixture()
			sh := f.handler(t, "domain "+configTestHost, nil)
			var handler http.Handler = sh
			path, etag, status := "/", "", 502
			switch name {
			case "content":
				path, status = "/content/"+f.index, 200
			case "root seq":
				path, status = "/?seq=-1", 404
			case "rate limited":
				sh.limiter = newLimiter(1, 1)
				now := time.Now()
				sh.limiter.now = func() time.Time { return now }
				warm := configRequest(sh, configTestHost, "/exact", "")
				requireConfigHeaders(t, warm.Result().Header, true, true)
				status = 429
			case "invalid map":
				f.g.set(f.mapOut, "{")
			case "map error", "map error 304":
				delete(f.g.nodes, f.mapOut)
				if name == "map error 304" {
					etag, status = `"`+f.mapOut+`"`, 304
				}
			case "non-map", "non-map 304":
				f.v.versions[f.origin] = []string{f.origin}
				status = 200
				if name == "non-map 304" {
					etag, status = `"`+f.origin+`"`, 304
				}
			case "entry fetch error":
				delete(f.g.nodes, f.index)
			case "HTTP redirect":
				handler, status = httpRedirectHandler(sh.policy, "", nil), 308
				got := requestSite(sh, "/exact", nil)
				requireConfigHeaders(t, got.Result().Header, true, false)
			}
			if name == "HTTP redirect" {
				r := httptest.NewRequest(http.MethodGet, "http://"+configTestHost+path, nil)
				got := httptest.NewRecorder()
				handler.ServeHTTP(got, r)
				if got.Code != status {
					t.Fatalf("redirect = %d", got.Code)
				}
				requireConfigHeaders(t, got.Result().Header, false, false)
				return
			}
			got := configRequest(handler, configTestHost, path, etag)
			if got.Code != status || status == 304 && got.Body.Len() != 0 {
				t.Fatalf("response = %d %q, want %d", got.Code, got.Body, status)
			}
			requireConfigHeaders(t, got.Result().Header, false, true)
		})
	}
}

func TestGatewaySiteConfigTLS(t *testing.T) {
	f := newConfigSiteFixture()
	sh := f.handler(t, "domain "+configTestHost, nil)
	router := &Router{Sites: sh, API: http.NotFoundHandler(), APIHost: "api.example.org"}
	server := httptest.NewTLSServer(router)
	defer server.Close()
	req, err := http.NewRequest(http.MethodGet, server.URL+"/claim/tls", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = configTestHost
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || string(body) != "<h1>home</h1>" {
		t.Fatalf("TLS response = %d %q (%v)", res.StatusCode, body, err)
	}
	requireConfigHeaders(t, res.Header, true, true)
}
