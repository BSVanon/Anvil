package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAdminSiteFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0640); err != nil {
		t.Fatal(err)
	}
}

func TestAdminSitesSourcesWritesAndRootRefusal(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	operator := filepath.Join(dir, "operator.conf")
	registrations := filepath.Join(dir, "registrations.conf")
	writeAdminSiteFile(t, root, "domain root.example\n")
	writeAdminSiteFile(t, registrations, "domain member.example\n")
	reloads := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		RootSitesFile: root, OperatorSitesFile: operator, RegistrationSitesFile: registrations,
	}})
	srv.SetAdminSiteReload(func() { reloads++ })

	listed := tokenAdminRequest(srv, http.MethodGet, "/admin/sites", "token", "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"source":"operator"`) || !strings.Contains(listed.Body.String(), `"source":"registration"`) {
		t.Fatalf("site list = %d %s", listed.Code, listed.Body.String())
	}
	added := tokenAdminRequest(srv, http.MethodPost, "/admin/sites", "token", `{"entry":"operator.example"}`)
	if added.Code != http.StatusCreated || reloads != 1 || !strings.Contains(added.Body.String(), `"source":"overlay"`) {
		t.Fatalf("site add = %d %s, reloads %d", added.Code, added.Body.String(), reloads)
	}
	raw, _ := os.ReadFile(operator)
	if !strings.Contains(string(raw), "domain operator.example") {
		t.Fatalf("operator site file = %q", raw)
	}
	rootDelete := tokenAdminRequest(srv, http.MethodDelete, "/admin/sites/root.example", "token", "")
	if rootDelete.Code != http.StatusConflict || !strings.Contains(rootDelete.Body.String(), "root-only: use sudo anvil gateway site remove") {
		t.Fatalf("root delete = %d %s", rootDelete.Code, rootDelete.Body.String())
	}
	memberDelete := tokenAdminRequest(srv, http.MethodDelete, "/admin/sites/member.example", "token", "")
	if memberDelete.Code != http.StatusOK || reloads != 2 {
		t.Fatalf("member delete = %d %s, reloads %d", memberDelete.Code, memberDelete.Body.String(), reloads)
	}
}
