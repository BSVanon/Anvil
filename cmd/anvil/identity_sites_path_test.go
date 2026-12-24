package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An import replaces the gateway sites file where this server's own config
// keeps it, not at the canonical path the bundle names it by.
func TestIdentityImportWritesTheSitesFileWhereTheDeployedConfigKeepsIt(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target, kept := filepath.Join(base, "source"), filepath.Join(base, "target"), filepath.Join(base, "elsewhere")
	bundle := filepath.Join(base, "node.identity")
	writeHostLocalLayout(t, source, hostLocalSource)
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}

	keptSites := filepath.Join(kept, "my-sites.conf")
	writeHostLocalLayout(t, target, strings.Replace(hostLocalTarget, "[gateway]\n", "[gateway]\nsites_file = "+`"`+keptSites+`"`+"\n", 1))
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptSites, []byte("# this server's sites\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	canonicalSites := filepath.Join(target, "gateway-sites.conf")
	if err := os.WriteFile(canonicalSites, []byte("# not this server's sites file\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	identityConfigRoot = target
	var out bytes.Buffer
	result, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &out)
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out.String())
	}
	got, _ := os.ReadFile(keptSites)
	if string(got) != "# operator sites\ndomain example.test\n" {
		t.Errorf("the sites file at the kept path = %q", got)
	}
	if stale, _ := os.ReadFile(canonicalSites); string(stale) != "# not this server's sites file\n" {
		t.Errorf("the canonical path was written: %q", stale)
	}
	backups := 0
	for _, b := range result.Backups {
		if strings.HasPrefix(b, keptSites+".replaced-") {
			backups++
		}
	}
	if backups != 1 {
		t.Errorf("the replaced sites file was not backed up beside the kept path: %v", result.Backups)
	}
}

// A bundle never chooses where the sites file goes, whatever form its
// gateway.sites_file value has (a dotted key, an inline table, a multi-line
// string: forms the host-local merge cannot edit in place). The file goes
// to the deployed config's path, or the canonical one when it names none.
func TestIdentityImportNeverWritesTheSitesFileWhereTheBundleSaysAtAny(t *testing.T) {
	forms := map[string]func(escape string) string{
		"dotted key at the top": func(escape string) string {
			return "gateway.sites_file = \"" + escape + "\"\n" + strings.Replace(hostLocalSource, "sites_file = \"/srv/old/sites.conf\"\n", "", 1)
		},
		"inline table": func(escape string) string {
			return "gateway = { sites_file = \"" + escape + "\", https_listen = \":443\" }\n" + strings.Replace(
				strings.Replace(hostLocalSource, "[gateway]\n", "", 1), "sites_file = \"/srv/old/sites.conf\"\n", "", 1)
		},
		"multi-line string": func(escape string) string {
			return strings.Replace(hostLocalSource, "\"/srv/old/sites.conf\"", "\"\"\"\n"+escape+"\"\"\"", 1)
		},
	}
	for name, form := range forms {
		for _, deployedKeeps := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", deployed unset", true: ", deployed names a path"}[deployedKeeps], func(t *testing.T) {
				installIdentityTestSeams(t)
				base := t.TempDir()
				source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
				escape := filepath.Join(base, "escape", "evil.conf")
				if err := os.MkdirAll(filepath.Dir(escape), 0o755); err != nil {
					t.Fatal(err)
				}
				bundle := filepath.Join(base, "node.identity")
				writeHostLocalLayout(t, source, form(escape))
				identityConfigRoot = source
				if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
					t.Fatal(err)
				}
				deployed := hostLocalTarget
				want := filepath.Join(target, "gateway-sites.conf")
				if deployedKeeps {
					want = filepath.Join(base, "kept", "my-sites.conf")
					if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
						t.Fatal(err)
					}
					deployed = strings.Replace(hostLocalTarget, "[gateway]\n", "[gateway]\nsites_file = \""+want+"\"\n", 1)
				}
				writeHostLocalLayout(t, target, deployed)
				if err := os.WriteFile(want, []byte("# this server's sites\n"), 0o640); err != nil {
					t.Fatal(err)
				}
				identityConfigRoot = target
				var out bytes.Buffer
				if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &out); err != nil {
					t.Fatalf("import: %v\n%s", err, out.String())
				}
				if entries, _ := os.ReadDir(filepath.Dir(escape)); len(entries) != 0 {
					t.Fatalf("the bundle's path was written: %v", entries)
				}
				if got, _ := os.ReadFile(want); string(got) != "# operator sites\ndomain example.test\n" {
					t.Errorf("the sites file at %s = %q", want, got)
				}
			})
		}
	}
}
