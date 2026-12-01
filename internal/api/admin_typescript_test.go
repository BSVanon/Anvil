package api

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"net/http/httptest"
)

func TestAdminTypeScriptAuthFetchInterop(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			t.Skip("node is unavailable; skipping real TypeScript AuthFetch interop")
		}
		t.Fatalf("locate node: %v", err)
	}
	_, source, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "..", ".."))
	module := filepath.Join(root, "sdk", "ts", "node_modules", "@bsv", "sdk", "dist", "esm", "mod.js")
	if _, err := os.Stat(module); err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("inspect TypeScript SDK module: %v", err)
		}
		git := exec.Command("git", "rev-parse", "--git-common-dir")
		git.Dir = root
		if common, gitErr := git.Output(); gitErr == nil {
			commonDir := strings.TrimSpace(string(common))
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(root, commonDir)
			}
			module = filepath.Join(filepath.Dir(commonDir), "sdk", "ts", "node_modules", "@bsv", "sdk", "dist", "esm", "mod.js")
		}
	}
	if _, err := os.Stat(module); err != nil {
		if os.IsNotExist(err) {
			t.Skip("sdk/ts/node_modules/@bsv/sdk is unavailable; skipping real TypeScript AuthFetch interop")
		}
		t.Fatalf("inspect TypeScript SDK module: %v", err)
	}
	_, nodeHex, nodeWallet := newKeyWallet(t)
	operatorPrivate, operatorHex, _ := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		Admin: AdminConfig{OperatorKeys: []string{operatorHex}},
	})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	defer server.Close()

	script := filepath.Join(t.TempDir(), "admin-authfetch.mjs")
	sourceText := `
import { pathToFileURL } from 'node:url'
const sdk = await import(pathToFileURL(process.argv[2]).href)
const wallet = new sdk.ProtoWallet(sdk.PrivateKey.fromHex(process.argv[4]))
const response = await new sdk.AuthFetch(wallet).fetch(process.argv[3] + '/admin/node', { method: 'GET' })
const body = await response.text()
if (response.status !== 200) throw new Error('status ' + response.status + ': ' + body)
console.log(response.status)
`
	if err := os.WriteFile(script, []byte(sourceText), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, script, module, server.URL, operatorPrivate.Hex()) // #nosec G204 -- fixed local test inputs
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("TypeScript AuthFetch failed: %v\n%s", err, output)
	}
	if strings.TrimSpace(string(output)) != "200" {
		t.Fatal(fmt.Sprintf("TypeScript AuthFetch output = %q, want 200", output))
	}
}
