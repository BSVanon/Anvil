package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"
)

const baseCORSAllowedHeadersGolden = "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, X-Topics, x-includes-off-chain-values, x-aggregation, X-BSV-Topic, X-Overlay-Cursor, X-Overlay-Want-Complete, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout, x-bsv-channel, x-bsv-channel-seq, x-bsv-channel-amount, x-bsv-channel-sig"

const baseCORSExposedHeadersGolden = "X-Overlay-Gasp-Enabled, X-Overlay-Gasp-Initial-Sync-Done, X-Overlay-Gasp-Last-Sync-Unix, X-Overlay-Gasp-Interval-Secs, X-Overlay-Gasp-Topic-Sync-Done, X-Overlay-Truncated, X-Overlay-Cursor, X-Overlay-Omitted, X-Overlay-Complete, X-Overlay-Total, X-BEEF-Source, X-BEEF-Subject-Proven, x-bsv-sats, x-bsv-server, x-bsv-channel-accept, x-bsv-channel-terms, x-bsv-channel-seq, x-bsv-channel-amount, x-bsv-channel-balance, x-bsv-channel-error, Retry-After"

const basePaidAllowedHeadersGolden = baseCORSAllowedHeadersGolden + ", X-BSV-Auth-Version, X-BSV-Auth-Message-Type, X-BSV-Auth-Identity-Key, X-BSV-Auth-Nonce, X-BSV-Auth-Your-Nonce, X-BSV-Auth-Signature, X-BSV-Auth-Request-ID, X-BSV-Auth-Requested-Certificates"

const basePaidExposedHeadersGolden = baseCORSExposedHeadersGolden + ", X-BSV-Payment-Version, X-BSV-Payment-Satoshis-Required, X-BSV-Payment-Derivation-Prefix, X-BSV-Payment-Satoshis-Paid, X-BSV-Auth-Version, X-BSV-Auth-Message-Type, X-BSV-Auth-Identity-Key, X-BSV-Auth-Nonce, X-BSV-Auth-Your-Nonce, X-BSV-Auth-Signature, X-BSV-Auth-Request-ID, X-BSV-Auth-Requested-Certificates"

// TestContentIsolationOffPreflightsMatchBaseGolden records the complete
// preflight replies derived from the pre-S9 middleware at base 11e9b6a0:
// writePaidPreflight selected lists only from paidCORS* and never inspected the
// requested headers. Status, every header, and body are compared.
func TestContentIsolationOffPreflightsMatchBaseGolden(t *testing.T) {
	routes := []struct{ name, method, path string }{
		{"status", http.MethodGet, "/status"},
		{"content", http.MethodGet, "/content/" + corsPreflightTxID + "_0"},
		{"operator", http.MethodPost, "/node/publish"},
	}
	for _, priced := range []bool{false, true} {
		for _, signed := range []bool{false, true} {
			for _, route := range routes {
				name := route.name
				if priced {
					name += "/priced"
				} else {
					name += "/free"
				}
				if signed {
					name += "/signed"
				} else {
					name += "/unsigned"
				}
				t.Run(name, func(t *testing.T) {
					srv := testServer(t)
					if priced {
						srv.paymentGate = &PaymentGate{brc105: &brc105Gate{}}
					}
					req := httptest.NewRequest(http.MethodOptions, route.path, nil)
					req.Header.Set("Origin", "https://app.example")
					req.Header.Set("Access-Control-Request-Method", route.method)
					if signed {
						req.Header.Set("Access-Control-Request-Headers", "X-BSV-Auth-Version, X-BSV-Auth-Signature")
					} else {
						req.Header.Set("Access-Control-Request-Headers", "Content-Type")
					}
					rec := httptest.NewRecorder()
					srv.Handler().ServeHTTP(rec, req)

					paidLists := priced && route.name == "status"
					want := basePreflightGolden(paidLists)
					got := contentGoldenReply{Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("response:\n got %d %#v %q\nwant %d %#v %q", got.Status, got.Header, got.Body, want.Status, want.Header, want.Body)
					}
				})
			}
		}
	}
}

func basePreflightGolden(paid bool) contentGoldenReply {
	allowed, exposed := baseCORSAllowedHeadersGolden, baseCORSExposedHeadersGolden
	if paid {
		allowed, exposed = basePaidAllowedHeadersGolden, basePaidExposedHeadersGolden
	}
	return contentGoldenReply{
		Status: http.StatusNoContent,
		Header: http.Header{
			"Access-Control-Allow-Headers":  {allowed},
			"Access-Control-Allow-Methods":  {"GET, POST, DELETE, OPTIONS"},
			"Access-Control-Allow-Origin":   {"*"},
			"Access-Control-Expose-Headers": {exposed},
		},
		Body: "",
	}
}

// TestContentIsolationOffContentFormsMatchBaseGolden replays the content
// shapes relevant to isolation against the byte-for-byte pre-S9 recording that
// already exists at the base commit. Navigation headers must not change any
// status, header, or body while the feature is off.
func TestContentIsolationOffContentFormsMatchBaseGolden(t *testing.T) {
	data, err := os.ReadFile(contentGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []contentGoldenReply
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	wantByName := make(map[string]contentGoldenReply)
	for _, reply := range recorded {
		wantByName[reply.Name] = reply
	}

	a, b, directory, raw := contentGoldenSet()
	srv := contentGoldenNode(t, raw, false)
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{
			a + "_0": {a + "_0", a + "_1", a + "_2"}, directory + "_0": {directory + "_0"},
		},
		content: map[string]string{a + "_2": a + "_1"},
		stable:  map[string]bool{a + "_0": true, directory + "_0": true},
	}, 30*time.Second)

	for _, name := range []string{
		"versions: plain text",
		"versions: map path sequence redirect",
		"versions: map explicit query redirect",
		"versions: map plain redirect",
		"versions: map plain raw",
	} {
		want, ok := wantByName[name]
		if !ok {
			t.Fatalf("base golden omits %q", name)
		}
		for _, navigation := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/plain", true: "/navigation"}[navigation], func(t *testing.T) {
				req := httptest.NewRequest(want.Method, want.Path, nil)
				req.Host = "localhost"
				if navigation {
					req.Header.Set("Sec-Fetch-Mode", "navigate")
					req.Header.Set("Sec-Fetch-Dest", "document")
				}
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				got := contentGoldenReply{Name: want.Name, Method: want.Method, Path: want.Path, Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("response:\n got %d %#v %q\nwant %d %#v %q", got.Status, got.Header, got.Body, want.Status, want.Header, want.Body)
				}
			})
		}
	}

	// The pre-S9 ContentDirectory path supplies the fixed headers below in
	// addition to the recorded CORS lists; unlike the ordinary content fixture,
	// its response includes the entry ETag and both directory mirror headers.
	directoryPath := "/content/" + directory + "_0/"
	directoryWant := contentGoldenReply{
		Name: "versions: directory root", Method: http.MethodGet, Path: directoryPath, Status: http.StatusOK,
		Header: http.Header{
			"Access-Control-Allow-Headers":  {baseCORSAllowedHeadersGolden},
			"Access-Control-Allow-Methods":  {"GET, POST, DELETE, OPTIONS"},
			"Access-Control-Allow-Origin":   {"*"},
			"Access-Control-Expose-Headers": {baseCORSExposedHeadersGolden + ", X-Outpoint, X-Site-Map"},
			"Cache-Control":                 {"public, max-age=86400, immutable"},
			"Content-Type":                  {"text/html"},
			"Etag":                          {`"` + a + `_1"`},
			"X-Outpoint":                    {a + "_1"},
			"X-Site-Map":                    {directory + "_0"},
		},
		Body: `<html><img src="/content/` + b + `_0"></html>`,
	}
	for _, navigation := range []bool{false, true} {
		t.Run(directoryWant.Name+map[bool]string{false: "/plain", true: "/navigation"}[navigation], func(t *testing.T) {
			req := httptest.NewRequest(directoryWant.Method, directoryWant.Path, nil)
			req.Host = "localhost"
			if navigation {
				req.Header.Set("Sec-Fetch-Mode", "navigate")
				req.Header.Set("Sec-Fetch-Dest", "document")
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			got := contentGoldenReply{Name: directoryWant.Name, Method: directoryWant.Method, Path: directoryWant.Path, Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
			if !reflect.DeepEqual(got, directoryWant) {
				t.Fatalf("response:\n got %d %#v %q\nwant %d %#v %q", got.Status, got.Header, got.Body, directoryWant.Status, directoryWant.Header, directoryWant.Body)
			}
		})
	}
}
