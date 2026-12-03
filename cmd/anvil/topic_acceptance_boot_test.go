package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestTopicAcceptanceAddRestartSubmitAndLookupRoutes(t *testing.T) {
	node := newAcceptanceNode(t, "declared-add")
	source := writeAcceptanceDeclaration(t, "51")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, source)
	seedAcceptanceFunding(t, node)
	node.start(t)
	node.waitForReady(t)
	atomic, _ := submitAcceptanceOutput(t, node)
	assertAcceptanceLookup(t, node, "/lookup", false)
	assertAcceptanceLookup(t, node, "/overlay/query", false)

	node.stop(t)
	runTopicCLIAsRoot(t, "remove", "-config", node.configPath, "tm_neutral")
	runTopicCLIAsRoot(t, "prune", "-config", node.configPath, "tm_neutral")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, source)
	restartAcceptanceNode(t, node)
	submitAcceptanceAtomic(t, node, atomic)
	assertAcceptanceLookup(t, node, "/lookup", false)

	node.stop(t)
	runTopicCLIAsRoot(t, "remove", "-config", node.configPath, "tm_neutral")
	edited := writeAcceptanceDeclaration(t, "00")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, edited)
	restartAcceptanceNode(t, node)
	assertAcceptanceLookup(t, node, "/lookup", true)
}

func TestTopicAcceptanceRemoveRestartRevokesRegistrationKeepsStorage(t *testing.T) {
	node := newAcceptanceNode(t, "declared-remove")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, writeAcceptanceDeclaration(t, "51"))
	seedAcceptanceFunding(t, node)
	node.start(t)
	node.waitForReady(t)
	_, tx := submitAcceptanceOutput(t, node)
	node.stop(t)
	runTopicCLIAsRoot(t, "remove", "-config", node.configPath, "tm_neutral")
	restartAcceptanceNode(t, node)
	for _, route := range []string{"/listTopicManagers", "/listLookupServiceProviders"} {
		body := acceptanceGET(t, node, route, "")
		if strings.Contains(body, "tm_neutral") || strings.Contains(body, "ls_neutral") {
			t.Fatalf("%s still registers removed declaration: %s", route, body)
		}
	}
	node.stop(t)
	directory, err := anviloverlay.NewDirectory(filepath.Join(node.dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	topic := "tm_neutral"
	if _, err := anvilstorage.New(directory.DB()).FindOutput(context.Background(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false); err != nil {
		t.Fatalf("remove deleted stored data before prune: %v", err)
	}
}

func TestTopicAcceptanceBadAndGoodFilesBootSurfacesRefusalAndServesGood(t *testing.T) {
	node := newAcceptanceNode(t, "declared-mixed")
	node.authToken = "topic-token"
	node.rewriteConfig(t, func(config string) string {
		return setOrInsertConfigValue(t, config, "api", "auth_token", `"topic-token"`)
	})
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, writeAcceptanceDeclaration(t, "51"))
	dir := filepath.Join(node.dataDir, "topics")
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tm_broken.json"), []byte(invalidNestedCaptureDeclaration()), 0o640); err != nil {
		t.Fatal(err)
	}
	seedAcceptanceFunding(t, node)
	node.start(t)
	node.waitForReady(t)
	admin := acceptanceGET(t, node, "/admin/topics", "topic-token")
	if !strings.Contains(admin, `"file":"bad.json"`) || !strings.Contains(admin, `"code":"bad_name"`) ||
		!strings.Contains(admin, `"file":"tm_broken.json"`) || !strings.Contains(admin, `"code":"invalid"`) ||
		!strings.Contains(admin, `"location":"admission.rules[0].captures[0].type"`) || strings.Contains(admin, dir) {
		t.Fatalf("admin did not surface refusal: %s", admin)
	}
	listed := captureStdout(t, func() { cmdTopic([]string{"list", "-json", "-config", node.configPath}) })
	if !strings.Contains(listed, `"file":"bad.json"`) || !strings.Contains(listed, `"file":"tm_broken.json"`) || !strings.Contains(listed, `"manager":"tm_neutral"`) {
		t.Fatalf("CLI list did not show good and bad files: %s", listed)
	}
	doctor := captureStdout(t, func() {
		cfg := mustAcceptanceConfig(t, node.configPath)
		if doctorDeclaredTopicCheck(cfg) != 2 {
			t.Fatal("doctor did not count both refused declarations")
		}
	})
	if !strings.Contains(doctor, "bad.json") || !strings.Contains(doctor, "bad_name") {
		t.Fatalf("doctor did not show refusal: %s", doctor)
	}
	submitAcceptanceOutput(t, node)
	assertAcceptanceLookup(t, node, "/lookup", false)
}

func TestTopicAcceptanceBuiltinOmissionStaysReserved(t *testing.T) {
	node := newAcceptanceNode(t, "builtin-omission")
	node.rewriteConfig(t, func(config string) string {
		return setOrInsertConfigValue(t, config, "overlay", "builtin_topics", `["tm_uhrp", "tm_users", "tm_identity", "tm_messagebox"]`)
	})
	dir := filepath.Join(node.dataDir, "topics")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	reserved := strings.ReplaceAll(acceptanceDeclaration("51"), "tm_neutral", "tm_kvstore")
	if err := os.WriteFile(filepath.Join(dir, "tm_kvstore.json"), []byte(reserved), 0o640); err != nil {
		t.Fatal(err)
	}
	node.start(t)
	node.waitForReady(t)
	managers := acceptanceGET(t, node, "/listTopicManagers", "")
	services := acceptanceGET(t, node, "/listLookupServiceProviders", "")
	if strings.Contains(managers, "tm_kvstore") || strings.Contains(services, "ls_kvstore") {
		t.Fatalf("disabled built-in registered: managers=%s services=%s", managers, services)
	}
	state := operations.List(dir, v3engine.ReservedTopicNames())
	if len(state.Refused) != 1 || state.Refused[0].Code != "reserved_name" {
		t.Fatalf("reserved declaration = %+v", state)
	}
}

func TestBuiltinTopicsWithoutMessageboxUsesDegradedMessagingPath(t *testing.T) {
	node := newAcceptanceNode(t, "without-messagebox")
	node.rewriteConfig(t, func(config string) string {
		return setOrInsertConfigValue(t, config, "overlay", "builtin_topics", `["tm_uhrp", "tm_users", "tm_identity", "tm_kvstore"]`)
	})
	node.start(t)
	node.waitForReady(t)
	services := acceptanceGET(t, node, "/listLookupServiceProviders", "")
	if strings.Contains(services, "ls_messagebox") || !node.statusOK() {
		t.Fatalf("messagebox omission did not degrade safely: %s", services)
	}
}

func newAcceptanceNode(t *testing.T, name string) *bootNode {
	t.Helper()
	node := newBootNode(t, name, "")
	node.rewriteConfig(t, func(config string) string {
		config = replaceConfigValue(t, config, "bsv", "nodes", fmt.Sprintf("[%q]", freeLoopbackAddress(t)))
		config = setOrInsertConfigValue(t, config, "bsv", "default_seeds", "false")
		return setOrInsertConfigValue(t, config, "bsv", "header_fallback_disabled", "true")
	})
	return node
}

func runTopicCLIAsRoot(t *testing.T, args ...string) {
	t.Helper()
	previous := effectiveUID
	effectiveUID = func() int { return 0 }
	defer func() { effectiveUID = previous }()
	cmdTopic(args)
}

func restartAcceptanceNode(t *testing.T, node *bootNode) {
	t.Helper()
	node.mu.Lock()
	node.stopped, node.exitErr = false, nil
	node.done = make(chan struct{})
	node.cmd = exec.Command(os.Args[0], "-test.run=^$")
	node.mu.Unlock()
	node.output.mu.Lock()
	node.output.b.Reset()
	node.output.mu.Unlock()
	node.start(t)
	node.waitForReady(t)
}

func writeAcceptanceDeclaration(t *testing.T, opcode string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "declaration.json")
	if err := os.WriteFile(path, []byte(acceptanceDeclaration(opcode)), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func acceptanceDeclaration(opcode string) string {
	return `{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"` + opcode + `"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`
}

func invalidNestedCaptureDeclaration() string {
	declaration := strings.NewReplacer(`"manager":"tm_neutral"`, `"manager":"tm_broken"`, `"service":"ls_neutral"`, `"service":"ls_broken"`).Replace(acceptanceDeclaration("51"))
	return strings.Replace(declaration, `"captures":{}`, `"captures":{"bad":{"from":{"literal":"x"},"type":"bogus"}}`, 1)
}

func submitAcceptanceOutput(t *testing.T, node *bootNode) ([]byte, *transaction.Transaction) {
	t.Helper()
	locking := script.Script{0x51}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &locking, Satoshis: 0})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	submitAcceptanceAtomic(t, node, atomic)
	return atomic, tx
}

func submitAcceptanceAtomic(t *testing.T, node *bootNode, atomic []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+node.apiListen+"/submit", bytes.NewReader(atomic))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("x-topics", "tm_neutral")
	resp, err := bootHTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"outputsToAdmit":[0]`)) {
		t.Fatalf("submit = %d %s", resp.StatusCode, body)
	}
}

func seedAcceptanceFunding(t *testing.T, node *bootNode) {
	t.Helper()
	store, err := headers.NewTestStore(filepath.Join(node.dataDir, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	overlaytest.SeedFundingBlock(t, store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertAcceptanceLookup(t *testing.T, node *bootNode, route string, empty bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"service": "ls_neutral", "query": map[string]any{}})
	resp, err := bootHTTPClient.Post("http://"+node.apiListen+route, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s = %d %s", route, resp.StatusCode, raw)
	}
	hasOutput := bytes.Contains(raw, []byte(txOutputMarker)) || bytes.Contains(raw, []byte(`"vout":0`)) || bytes.Contains(raw, []byte(`"outputs":[{`))
	if empty == hasOutput {
		t.Fatalf("%s empty=%t body=%s", route, empty, raw)
	}
}

const txOutputMarker = `"outputIndex":0`

func acceptanceGET(t *testing.T, node *bootNode, route, token string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+node.apiListen+route, nil)
	if token != "" {
		req.Header.Set("X-Anvil-Auth", token)
	}
	resp, err := bootHTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", route, resp.StatusCode, body)
	}
	return string(body)
}

func mustAcceptanceConfig(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
