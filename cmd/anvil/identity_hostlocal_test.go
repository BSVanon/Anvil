package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

const hostLocalSource = `# source server
[node]
name = "from-bundle"
mode = "gateway"
api_listen = "127.0.0.1:9333"
data_dir = "/srv/old/data"
listen = ":8333"

[gateway]
https_listen = ":443"
sites_file = "/srv/old/sites.conf"
http_listen = ":80"

[content]
tx_folder = "/srv/old/tx"

[api]
tls_cert = "/srv/old/cert.pem"
tls_key = "/srv/old/key.pem"
`

const hostLocalTarget = `[node]
name = "new-box"
mode = "gateway"
api_listen = "127.0.0.1:9444"
data_dir = "/srv/new/data"

[gateway]
https_listen = ":8443"
`

func writeHostLocalLayout(t *testing.T, root, config string) {
	t.Helper()
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, root, "a", "gateway", wif, true)
	if err := os.WriteFile(filepath.Join(root, "node-a.toml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
}

func importHostLocalBundle(t *testing.T, source, target string) (string, string) {
	t.Helper()
	installIdentityTestSeams(t)
	bundle := filepath.Join(t.TempDir(), "node.identity")
	writeHostLocalLayout(t, source, hostLocalSource)
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	writeHostLocalLayout(t, target, hostLocalTarget)
	identityConfigRoot = target
	var out bytes.Buffer
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &out); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(target, "node-a.toml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), out.String()
}

// Row 1282: an import keeps this server's own layout. Only the settings that
// are not host-local come from the bundle.
func TestIdentityImportKeepsHostLocalSettings(t *testing.T) {
	base := t.TempDir()
	got, output := importHostLocalBundle(t, filepath.Join(base, "source"), filepath.Join(base, "target"))
	var parsed struct {
		Node struct {
			Name      string `toml:"name"`
			APIListen string `toml:"api_listen"`
			DataDir   string `toml:"data_dir"`
			Listen    string `toml:"listen"`
		} `toml:"node"`
		Gateway struct {
			HTTPSListen string `toml:"https_listen"`
			HTTPListen  string `toml:"http_listen"`
			SitesFile   string `toml:"sites_file"`
		} `toml:"gateway"`
		Content struct {
			TxFolder string `toml:"tx_folder"`
		} `toml:"content"`
		API struct {
			TLSCert string `toml:"tls_cert"`
			TLSKey  string `toml:"tls_key"`
		} `toml:"api"`
	}
	if _, err := toml.Decode(got, &parsed); err != nil {
		t.Fatalf("merged config does not parse: %v\n%s", err, got)
	}
	if parsed.Node.Name != "from-bundle" {
		t.Errorf("node.name = %q; want the bundle's value", parsed.Node.Name)
	}
	if parsed.Node.APIListen != "127.0.0.1:9444" || parsed.Node.DataDir != "/srv/new/data" || parsed.Gateway.HTTPSListen != ":8443" {
		t.Errorf("deployed host-local values were overwritten: %+v", parsed)
	}
	if parsed.Node.Listen != "" || parsed.Gateway.HTTPListen != "" || parsed.Gateway.SitesFile != "" ||
		parsed.Content.TxFolder != "" || parsed.API.TLSCert != "" || parsed.API.TLSKey != "" {
		t.Errorf("bundle-only host-local values must not carry over: %+v", parsed)
	}
	if !strings.Contains(got, "# source server") {
		t.Errorf("bundle comments were lost:\n%s", got)
	}
	if !strings.Contains(output, "Kept this server's own node.data_dir.") {
		t.Errorf("import output does not name the kept settings:\n%s", output)
	}
}
