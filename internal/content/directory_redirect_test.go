package content

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func directoryTestTx(t *testing.T) (txid, rawHex, mapBody string) {
	t.Helper()
	mapBody = `{"index.html":"` + strings.Repeat("1", 64) + `_0"}`
	ord := func(contentType, body string) []byte {
		return envScript(t, hdr, "51", push([]byte(contentType)), "00", push([]byte(body)), "68", p2pk)
	}
	raw := buildTestTx([][]byte{
		ord("ord-fs/json", mapBody),
		ord("ord-fs/json", mapBody),
		ord("text/plain", "not a map"),
	})
	return realTxid(raw), hex.EncodeToString(raw), mapBody
}

func serveDirectoryPointer(s *Server, target, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.SetPathValue("origin", origin)
	rec := httptest.NewRecorder()
	s.ServeContent(rec, req)
	return rec
}

func serveDirectoryBase(s *Server, target, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.SetPathValue("origin", origin)
	rec := httptest.NewRecorder()
	s.serveContent(rec, req, false)
	return rec
}

func TestRawDoesNotChangeNonMapContent(t *testing.T) {
	txid, raw, _ := directoryTestTx(t)
	origin := txid + "_2"
	s := NewServer("", &fakeTxSource{rawHex: raw}, nil, nil)
	s.SetVersions(&fakeVersions{
		versions:  map[string][]string{origin: {origin}},
		immutable: map[string]bool{origin: true},
	}, 30*time.Second)

	for _, tc := range []struct {
		name, pointer, query string
	}{
		{"plain", origin, ""},
		{"latest query", origin, "?seq=-1"},
		{"explicit query", origin, "?seq=0"},
		{"path sequence", origin + ":0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			without := serveDirectoryPointer(s, "/content/"+tc.pointer+tc.query, tc.pointer)
			separator := "?"
			if tc.query != "" {
				separator = "&"
			}
			with := serveDirectoryPointer(s, "/content/"+tc.pointer+tc.query+separator+"raw=1", tc.pointer)
			if with.Code != without.Code || with.Body.String() != without.Body.String() || !reflect.DeepEqual(with.Header(), without.Header()) {
				t.Fatalf("raw changed response: got %d %v %q, want %d %v %q", with.Code, with.Header(), with.Body.String(), without.Code, without.Header(), without.Body.String())
			}
		})
	}
}

func TestContentAndDirectoryShareStrictOutpointParser(t *testing.T) {
	txid, raw, _ := directoryTestTx(t)
	s := NewServer("", &fakeTxSource{rawHex: raw}, nil, nil)
	origin := txid + "_+0"
	direct := serveDirectoryPointer(s, "/content/"+origin, origin)
	req := httptest.NewRequest(http.MethodGet, "/content/"+origin+"/index.html", nil)
	directory := httptest.NewRecorder()
	if _, ok := s.ResolveDirectoryPointer(directory, req, origin); ok {
		t.Fatal("directory parser accepted a signed vout")
	}
	if direct.Code != http.StatusBadRequest || directory.Code != direct.Code || directory.Body.String() != direct.Body.String() {
		t.Fatalf("parser responses: content %d %q, directory %d %q", direct.Code, direct.Body.String(), directory.Code, directory.Body.String())
	}
}

func TestRawMapAndBareDirectoryRedirectAcrossPointerForms(t *testing.T) {
	txid, raw, mapBody := directoryTestTx(t)
	origin, latest := txid+"_0", txid+"_1"
	s := NewServer("", &fakeTxSource{rawHex: raw}, nil, nil)
	s.SetVersions(&fakeVersions{
		versions:  map[string][]string{origin: {origin, latest}},
		immutable: map[string]bool{latest: true},
	}, 30*time.Second)

	for _, tc := range []struct {
		name, pointer, query, rawCache, redirectCache, outpoint, ordSeq string
	}{
		{"plain", origin, "", ImmutableCacheControl, ImmutableCacheControl, "", ""},
		{"latest query", origin, "?seq=-1", "no-store", "no-store", latest, "1"},
		{"explicit query", origin, "?seq=1", VersionImmutableCacheControl, VersionImmutableCacheControl, latest, "1"},
		{"path latest", origin + ":-1", "", "no-store", "no-store", latest, "1"},
		{"path sequence", origin + ":1", "", VersionImmutableCacheControl, VersionImmutableCacheControl, latest, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			separator := "?"
			if tc.query != "" {
				separator = "&"
			}
			rawResponse := serveDirectoryPointer(s, "/content/"+tc.pointer+tc.query+separator+"raw", tc.pointer)
			baseResponse := serveDirectoryBase(s, "/content/"+tc.pointer+tc.query, tc.pointer)
			if rawResponse.Code != baseResponse.Code || rawResponse.Body.String() != baseResponse.Body.String() || !reflect.DeepEqual(rawResponse.Header(), baseResponse.Header()) {
				t.Fatalf("raw map differs from base response: got %d %v %q, want %d %v %q", rawResponse.Code, rawResponse.Header(), rawResponse.Body.String(), baseResponse.Code, baseResponse.Header(), baseResponse.Body.String())
			}
			if rawResponse.Code != http.StatusOK || rawResponse.Body.String() != mapBody || rawResponse.Header().Get("Content-Type") != "ord-fs/json" || rawResponse.Header().Get("Location") != "" {
				t.Fatalf("raw map = %d %v %q", rawResponse.Code, rawResponse.Header(), rawResponse.Body.String())
			}
			if rawResponse.Header().Get("Cache-Control") != tc.rawCache || rawResponse.Header().Get(OutpointHeader) != tc.outpoint || rawResponse.Header().Get(OrdSeqHeader) != tc.ordSeq || rawResponse.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatalf("raw map headers = %v", rawResponse.Header())
			}
			if tc.ordSeq != "" {
				for _, name := range []string{OriginHeader, OutpointHeader, OrdSeqHeader} {
					if !strings.Contains(rawResponse.Header().Get("Access-Control-Expose-Headers"), name) {
						t.Fatalf("raw map does not expose %s: %v", name, rawResponse.Header())
					}
				}
			}

			redirect := serveDirectoryPointer(s, "/content/"+tc.pointer+tc.query, tc.pointer)
			wantLocation := "/content/" + tc.pointer + "/index.html" + tc.query
			if redirect.Code != http.StatusFound || redirect.Header().Get("Location") != wantLocation || redirect.Header().Get("Cache-Control") != tc.redirectCache {
				t.Fatalf("redirect = %d to %q headers %v, want %q", redirect.Code, redirect.Header().Get("Location"), redirect.Header(), wantLocation)
			}
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/content/"+origin+":1/index.html", nil)
	rec := httptest.NewRecorder()
	pointer, ok := s.ResolveDirectoryPointer(rec, req, origin+":1")
	if !ok || pointer.Outpoint != latest || pointer.CacheControl != VersionImmutableCacheControl {
		t.Fatalf("directory pointer = %+v, ok %v, response %d %q", pointer, ok, rec.Code, rec.Body.String())
	}
}
