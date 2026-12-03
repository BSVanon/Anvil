package api

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

const v1GenesisHash = "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"

// Genesis header, 80 wire bytes, hex.
const v1GenesisWireHex = "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c"

func TestChaintracksV1ChainAndInfoShape(t *testing.T) {
	srv := testServer(t)
	code, resp := fetchChaintracks(t, srv, "/getChain")
	if code != http.StatusOK || resp["status"] != "success" || resp["value"] != "main" {
		t.Fatalf("getChain: %d %#v", code, resp)
	}
	code, resp = fetchChaintracks(t, srv, "/getInfo")
	if code != http.StatusOK || resp["status"] != "success" {
		t.Fatalf("getInfo: %d %#v", code, resp)
	}
	v := resp["value"].(map[string]interface{})
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	if len(keys) != 7 {
		t.Fatalf("getInfo fields: %v", keys)
	}
	if v["chain"] != "main" || v["heightBulk"].(float64) != 0 || v["heightLive"].(float64) != 0 || v["storage"] == "" {
		t.Fatalf("getInfo values: %#v", v)
	}
	for _, k := range []string{"bulkIngestors", "liveIngestors", "packages"} {
		if arr, ok := v[k].([]interface{}); !ok || len(arr) != 0 {
			t.Fatalf("getInfo %s must be an empty array: %#v", k, v[k])
		}
	}
}

func TestChaintracksV1TipShape(t *testing.T) {
	srv := testServer(t)
	code, resp := fetchChaintracks(t, srv, "/findChainTipHashHex")
	if code != http.StatusOK || resp["status"] != "success" || resp["value"] != v1GenesisHash {
		t.Fatalf("tip hash: %d %#v", code, resp)
	}
	code, resp = fetchChaintracks(t, srv, "/findChainTipHeaderHex")
	if code != http.StatusOK || resp["status"] != "success" {
		t.Fatalf("tip header: %d %#v", code, resp)
	}
	v := resp["value"].(map[string]interface{})
	want := []string{"version", "previousHash", "merkleRoot", "time", "bits", "nonce", "height", "hash"}
	if len(v) != len(want) {
		t.Fatalf("tip header fields: %#v", v)
	}
	for _, k := range want {
		if _, ok := v[k]; !ok {
			t.Fatalf("tip header missing %s: %#v", k, v)
		}
	}
	if v["hash"] != v1GenesisHash || v["height"].(float64) != 0 ||
		v["merkleRoot"] != "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b" {
		t.Fatalf("tip header values: %#v", v)
	}
	// Same value shape as the existing by-height route.
	_, byHeight := fetchChaintracks(t, srv, "/findHeaderHexForHeight?height=0")
	if !reflect.DeepEqual(byHeight["value"], v) {
		t.Fatalf("tip header differs from by-height shape: %#v vs %#v", byHeight["value"], v)
	}
}

func TestChaintracksV1GetHeaders(t *testing.T) {
	srv := testServer(t)
	code, resp := fetchChaintracks(t, srv, "/getHeaders?height=0&count=1")
	if code != http.StatusOK || resp["status"] != "success" || resp["value"] != v1GenesisWireHex {
		t.Fatalf("getHeaders: %d %#v", code, resp)
	}
	// Huge count clamps and truncates at the tip.
	code, resp = fetchChaintracks(t, srv, "/getHeaders?height=0&count=4000000000")
	if code != http.StatusOK || resp["value"] != v1GenesisWireHex {
		t.Fatalf("clamped getHeaders: %d %#v", code, resp)
	}
	// Past the tip: success with an empty string.
	code, resp = fetchChaintracks(t, srv, "/getHeaders?height=5&count=3")
	if v, ok := resp["value"]; code != http.StatusOK || !ok || v != "" {
		t.Fatalf("past-tip getHeaders: %d %#v", code, resp)
	}
	for _, path := range []string{
		"/getHeaders", "/getHeaders?height=0", "/getHeaders?count=1",
		"/getHeaders?height=-1&count=1", "/getHeaders?height=0&count=0", "/getHeaders?height=x&count=1",
		"/getHeaders?height=0&count=99999999999",
	} {
		code, resp = fetchChaintracks(t, srv, path)
		if code != http.StatusBadRequest || resp["status"] != "error" || resp["error"] == "" {
			t.Fatalf("%s: want 400 error envelope, got %d %#v", path, code, resp)
		}
	}
}

func TestChaintracksV1ExtraCORSAndStoreFailure(t *testing.T) {
	srv := testServer(t)
	for _, path := range []string{"/getChain", "/getInfo", "/findChainTipHeaderHex", "/findChainTipHashHex", "/getHeaders?height=0&count=1"} {
		req := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("%s: want 200 with CORS *, got %d %q", path, w.Code, w.Header().Get("Access-Control-Allow-Origin"))
		}
	}
	srv.headerStore.Close()
	for _, path := range []string{"/findChainTipHeaderHex", "/findChainTipHashHex", "/getHeaders?height=0&count=1"} {
		code, resp := fetchChaintracks(t, srv, path)
		if code != http.StatusInternalServerError || resp["code"] != "ERR_INTERNAL" {
			t.Fatalf("%s: store failure got %d %#v", path, code, resp)
		}
	}
}
