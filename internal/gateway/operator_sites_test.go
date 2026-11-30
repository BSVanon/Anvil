package gateway

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestAllowlistMergesAndHotReloadsOperatorSiteOverlay(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	operator := OperatorSitesFile(dir)
	registrations := filepath.Join(dir, "registrations.conf")
	for path, body := range map[string]string{
		root:          "domain root.example\n",
		operator:      "domain operator.example\n",
		registrations: "domain member.example\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0640); err != nil {
			t.Fatal(err)
		}
	}
	allow := NewAllowlistWithSources(root, operator, registrations, "api.example", slog.Default())
	for _, domain := range []string{"root.example", "operator.example", "member.example"} {
		if !allow.Snapshot().HasDomain(domain) {
			t.Fatalf("merged allowlist omitted %s", domain)
		}
	}
	if err := os.WriteFile(operator, []byte("domain replacement.example\n"), 0640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	if allow.Snapshot().HasDomain("operator.example") || !allow.Snapshot().HasDomain("replacement.example") {
		t.Fatalf("operator overlay did not hot reload: %#v", allow.Snapshot())
	}
}

func TestOperatorSitesFileLivesInDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if got, want := OperatorSitesFile(dir), filepath.Join(dir, "gateway-operator-sites.conf"); got != want {
		t.Fatalf("operator sites path = %q, want %q", got, want)
	}
}
