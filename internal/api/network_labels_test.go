package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
)

type networkLabels struct {
	chaintracks, getChain, x402, manifest, info, lookupHint string
	settles                                                 bool
}

func readNetworkLabels(t *testing.T, srv *Server, settle string) networkLabels {
	t.Helper()
	var got networkLabels
	if _, resp := fetchChaintracks(t, srv, "/chaintracks/v2/network"); resp != nil {
		got.chaintracks, _ = resp["network"].(string)
	}
	if _, resp := fetchChaintracks(t, srv, "/getChain"); resp != nil {
		got.getChain, _ = resp["value"].(string)
	}
	for path, dst := range map[string]*string{"/.well-known/x402": &got.x402, "/.well-known/anvil": &got.manifest, "/.well-known/x402-info": &got.info} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		*dst, _ = body["network"].(string)
		if path == "/.well-known/x402" {
			endpoints, _ := body["endpoints"].([]any)
			for _, raw := range endpoints {
				entry, _ := raw.(map[string]any)
				if entry["path"] == "/overlay/lookup" {
					got.lookupHint, _ = entry["description"].(string)
				}
			}
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/.well-known/x402-info", nil)
	req.Header.Set("Accept", "text/markdown")
	srv.Handler().ServeHTTP(w, req)
	got.settles = strings.Contains(w.Body.String(), "All payments settle on BSV "+settle+".")
	return got
}

// TestNetworkLabelsFollowTheTable: chaintracks' network, the x402 discovery
// and info documents, the manifest and the catalog's lookup hint name the
// node's network: on mainnet exactly the values BASE served.
func TestNetworkLabelsFollowTheTable(t *testing.T) {
	srv := catalogServer(t, false)
	main := readNetworkLabels(t, srv, "mainnet")
	if main.chaintracks != "main" || main.getChain != "main" || main.x402 != "bsv-mainnet" || main.manifest != "bsv-mainnet" || main.info != "bsv-mainnet" ||
		!strings.HasSuffix(main.lookupHint, "?topic=anvil:mainnet") || !main.settles {
		t.Fatalf("mainnet labels %+v", main)
	}

	t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
	chainnet.SetActive(chainnet.Testnet)
	test := readNetworkLabels(t, srv, "testnet")
	if test.chaintracks != "test" || test.getChain != "test" || test.x402 != "bsv-testnet" || test.manifest != "bsv-testnet" || test.info != "bsv-testnet" ||
		!strings.HasSuffix(test.lookupHint, "?topic=anvil:testnet") || !test.settles {
		t.Fatalf("testnet labels %+v", test)
	}
}

// TestNonceScriptFlagsAreNetworkFree: the unmined-spend flags the nonce check
// uses are the same under mainnet's and testnet's activation heights.
func TestNonceScriptFlagsAreNetworkFree(t *testing.T) {
	for _, n := range chainnet.Networks() {
		h := chainnet.For(n).ScriptHeights
		if got := h.BlockValidationFlags(^uint32(0), ^uint32(0)) &^ (scriptflag.Chronicle | scriptflag.UTXOAfterChronicle); got != nonceScriptFlags {
			t.Fatalf("%s flags 0x%x, nonce flags 0x%x", n, got, nonceScriptFlags)
		}
	}
}
