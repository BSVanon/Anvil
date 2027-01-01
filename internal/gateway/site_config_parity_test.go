package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestGatewayWatchConfigServingParity(t *testing.T) {
	type response struct {
		Status int
		Header http.Header
		Body   []byte
	}
	var responses []response
	for _, listed := range []bool{true, false} {
		f := newConfigSiteFixture()
		if listed {
			f.g.set(f.config, `{"v":1,"fallback":[{"prefix":"claim/","file":"index.html"}],"headers":{
				"cOnTeNt-sEcUrItY-pOlIcY":"default-src 'none'",
				"rEfErReR-pOlIcY":"no-referrer",
				"sTrIcT-tRaNsPoRt-SeCuRiTy":"max-age=123\ninvalid"
			}}`)
		} else {
			f.g.set(f.mapOut, string(siteMapJSON(siteMapPair("index.html", f.index),
				siteMapPair("exact", f.exact), siteMapPair("404.html", f.notFound))))
		}
		handler := f.handler(t, "domain "+configTestHost, nil)
		for _, tc := range []struct {
			path, body string
			code       int
		}{
			{"/exact", "exact wins", http.StatusOK},
			{"/claim/missing", "<h1>home</h1>", http.StatusOK},
			{"/outside", "custom missing", http.StatusNotFound},
		} {
			wantBody, wantStatus := tc.body, tc.code
			if !listed && tc.path == "/claim/missing" {
				wantBody, wantStatus = "custom missing", http.StatusNotFound
			}
			rec := configRequest(handler, configTestHost, tc.path, "")
			headers := rec.Result().Header
			if rec.Code != wantStatus || rec.Body.String() != wantBody {
				t.Errorf("listed=%t %s: got %d %q, want %d %q", listed, tc.path, rec.Code, rec.Body, wantStatus, wantBody)
			}
			for key, value := range map[string]string{"Content-Security-Policy": "default-src 'none'", "Referrer-Policy": "no-referrer"} {
				want := ""
				if listed {
					want = value
				}
				if got := headers.Get(key); got != want {
					t.Errorf("listed=%t %s: %s = %q, want %q", listed, tc.path, key, got, want)
				}
			}
			if _, present := headers["Strict-Transport-Security"]; present {
				t.Errorf("listed=%t %s: invalid HSTS reached the response", listed, tc.path)
			}
			responses = append(responses, response{rec.Code, headers, rec.Body.Bytes()})
		}
	}
	// The digest captures all status codes, header names and value slices,
	// and exact body bytes returned by SiteHandler at 3b3439cf.
	raw, err := json.Marshal(responses)
	if err != nil {
		t.Fatal(err)
	}
	const want = "532bd72d42eaf88b910c94db061b7dc8cef4d9729c8d26998fac5b4decaf93c8"
	if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want {
		t.Fatalf("serving digest = %s, want %s\nresponses: %s", got, want, raw)
	}
}
