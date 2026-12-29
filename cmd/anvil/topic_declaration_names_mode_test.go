package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func declarationWithNames(manager, service string) string {
	return strings.NewReplacer("tm_neutral", manager, "ls_neutral", service).Replace(acceptanceDeclaration("51"))
}

func TestTopicOfflineNameLimitDiagnostic(t *testing.T) {
	manager := "tm_" + strings.Repeat("a", 233)
	const want = "bad_name: name must follow BRC-87 and fit the 235-byte declaration file-name limit"
	for _, command := range []string{"reindex", "prune"} {
		if err := runTopicOffline(command, manager, nil, ""); err == nil || err.Error() != want {
			t.Errorf("%s oversized name: %v, want %q", command, err, want)
		}
		if err := runTopicOffline(command, "tm_a__b", nil, ""); err == nil || err.Error() != "manager name is invalid" {
			t.Errorf("%s malformed name: %v", command, err)
		}
	}
}

func TestDeclarationModeListingsAcrossRestarts(t *testing.T) {
	node := newAcceptanceNode(t, "declaration-mode")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, writeAcceptanceDeclaration(t, "51"))
	dir := filepath.Join(node.dataDir, "topics")
	path := filepath.Join(dir, "tm_neutral.json")
	base := acceptanceDeclaration("51")
	if err := os.WriteFile(filepath.Join(dir, "tm_described.json"), []byte(declarationWithNames("tm_described", "ls_described")), 0o640); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	seedAcceptanceFunding(t, node)
	node.start(t)
	node.waitForReady(t)
	submitAcceptanceOutput(t, node)
	paths := []string{"/listTopicManagers", "/listLookupServiceProviders"}
	golden := make([]string, len(paths))
	keys := []string{"tm_neutral", "ls_neutral"}
	for i, route := range paths {
		// Captured from the bcc8cfb3 binary with these same declarations.
		body, err := os.ReadFile(filepath.Join("testdata", "declaration_listings_v3.10.3", route[1:]+".json"))
		if err != nil {
			t.Fatal(err)
		}
		golden[i] = string(body)
		if got := acceptanceGET(t, node, route, ""); got != golden[i] {
			t.Fatalf("initial %s differs from v3.10.3\ngot  %s\nwant %s", route, got, golden[i])
		}
		var listing map[string]json.RawMessage
		if err := json.Unmarshal([]byte(golden[i]), &listing); err != nil || len(listing) < 3 || listing[keys[i]] == nil {
			t.Fatalf("initial %s: %s / %v", route, golden[i], err)
		}
	}
	for _, mode := range []string{"strict", "federated", ""} {
		body := base
		if mode != "" {
			body = base[:len(base)-1] + `,"mode":"` + mode + `"}`
		}
		node.stop(t)
		write(body)
		restartAcceptanceNode(t, node)
		for i, route := range paths {
			prefix := `"` + keys[i] + `":`
			start := strings.Index(golden[i], prefix)
			end := start + strings.IndexByte(golden[i][start:], '}')
			want := golden[i]
			if mode != "" {
				want = want[:end] + `,"mode":"` + mode + `"` + want[end:]
			}
			if got := acceptanceGET(t, node, route, ""); got != want {
				t.Errorf("%s with mode %q\ngot  %s\nwant %s", route, mode, got, want)
			}
		}
		if mode != "" {
			var admin struct {
				Active []operations.Entry `json:"active"`
			}
			raw := acceptanceGET(t, node, "/admin/topics", node.authToken)
			if err := json.Unmarshal([]byte(raw), &admin); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(admin.Active, func(entry operations.Entry) bool {
				return entry.Manager == "tm_neutral" && !entry.ReindexSuggested
			}) {
				t.Fatal("mode edit with stored outputs must finish the new index rebuild at boot")
			}
		}
	}
}

func TestDeclarationModeAndAdvertisabilityOperatorListings(t *testing.T) {
	node := newAcceptanceNode(t, "declaration-operator")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, writeAcceptanceDeclaration(t, "51"))
	dir := filepath.Join(node.dataDir, "topics")
	modeBody := strings.Replace(declarationWithNames("tm_x1", "ls_x1"), "{", `{"mode":"federated",`, 1)
	if err := os.WriteFile(filepath.Join(dir, "tm_x1.json"), []byte(modeBody), 0o640); err != nil {
		t.Fatal(err)
	}
	seedAcceptanceFunding(t, node)
	node.start(t)
	node.waitForReady(t)

	var cli operations.State
	raw := captureStdout(t, func() { cmdTopic([]string{"list", "-json", "-config", node.configPath}) })
	if err := json.Unmarshal([]byte(raw), &cli); err != nil {
		t.Fatal(err)
	}
	var admin struct {
		Active []operations.Entry `json:"active"`
		OnDisk operations.State   `json:"on_disk"`
	}
	adminRaw := acceptanceGET(t, node, "/admin/topics", node.authToken)
	if err := json.Unmarshal([]byte(adminRaw), &admin); err != nil ||
		!reflect.DeepEqual(cli, admin.OnDisk) || !reflect.DeepEqual(cli.Loaded, admin.Active) {
		t.Fatalf("CLI and admin differ: cli=%s admin=%s (%v)", raw, adminRaw, err)
	}
	for _, text := range []string{raw, adminRaw} {
		if strings.Count(text, `"ship_advertisable":false`) == 0 ||
			strings.Count(text, `"ship_advertisable":true`) == 0 ||
			strings.Count(text, `"mode":"federated","ship_advertisable":false`) == 0 {
			t.Fatalf("operator JSON is missing declaration mode or name eligibility: %s", text)
		}
	}
	for _, output := range []string{
		captureStdout(t, func() { cmdTopic([]string{"list", "-config", node.configPath}) }),
		captureStdout(t, func() { doctorDeclaredTopicCheck(mustAcceptanceConfig(t, node.configPath)) }),
	} {
		if !strings.Contains(output, "ship_advertisable=true") || !strings.Contains(output, "ship_advertisable=false mode=federated") {
			t.Fatalf("operator text is missing declaration mode or name eligibility: %s", output)
		}
	}
}

func TestLongDeclarationSubmitLookupAndNamedPeerSync(t *testing.T) {
	stem := "color_" + strings.Repeat("01", 32) + "_0"
	manager, service := "tm_"+stem, "ls_"+stem
	topics := map[string][]byte{manager: []byte(declarationWithNames(manager, service))}
	start := func() (*v3engine.Handlers, *httptest.Server) {
		t.Helper()
		h, _, _, _ := newDeclaredKnobEngineFromJSON(t, topics, nil, false)
		mux := http.NewServeMux()
		h.Register(mux, nil)
		mux.HandleFunc("/member/requestSyncResponse", h.MemberRequestSyncResponse)
		mux.HandleFunc("/member/requestForeignGASPNode", h.MemberRequestForeignGASPNode)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return h, srv
	}
	_, source := start()
	tagged, tx := declaredKnobBEEF(t, 1)
	if status, _, body := postDeclaredKnob(t, source.URL, "/submit", tagged, []string{manager}); status != http.StatusOK || !bytes.Contains(body, []byte(`"outputsToAdmit":[0]`)) {
		t.Fatalf("long-name submit = %d %s", status, body)
	}
	assertLookup := func(server *httptest.Server, want bool) {
		t.Helper()
		query, err := json.Marshal(map[string]any{"service": service, "query": map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Post(server.URL+"/lookup", "application/json", bytes.NewReader(query))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK || bytes.Contains(raw, []byte(txOutputMarker)) != want {
			t.Fatalf("lookup want output=%t, got %d %s (%v)", want, res.StatusCode, raw, err)
		}
	}
	assertLookup(source, true)
	targetHandlers, target := start()
	assertLookup(target, false)
	peers := []string{source.URL}
	eng := targetHandlers.Engine
	eng.SyncConfiguration = buildSyncConfiguration(eng, peers)
	if err := syncNamedPeersOnce(t.Context(), eng, peers, source.Client(), source.Client(), slog.Default(), gaspstatus.New(60), nil); err != nil {
		t.Fatal(err)
	}
	outpoint := transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	out, err := eng.Storage.FindOutput(t.Context(), &outpoint, &manager, nil, false)
	if err != nil || out == nil {
		t.Fatalf("named-peer output = %v (%v)", out, err)
	}
	assertLookup(target, true)
}
