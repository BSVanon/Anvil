package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sitesfile"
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

func TestAdminSitePinWritesOverlayAndUnpins(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	overlay := filepath.Join(dir, "operator.conf")
	writeAdminSiteFile(t, root, "domain root.example\n")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{RootSitesFile: root, OperatorSitesFile: overlay}})
	pinned := tokenAdminRequest(srv, http.MethodPut, "/admin/sites/root.example/pin", "token", `{"seq":1}`)
	if pinned.Code != http.StatusOK || !strings.Contains(pinned.Body.String(), `"pin":"pin-seq 1"`) {
		t.Fatalf("pin = %d %s", pinned.Code, pinned.Body.String())
	}
	raw, _ := os.ReadFile(overlay)
	if !strings.Contains(string(raw), "domain root.example pin-seq 1") {
		t.Fatalf("overlay = %q", raw)
	}
	unpinned := tokenAdminRequest(srv, http.MethodDelete, "/admin/sites/root.example/pin", "token", "")
	if unpinned.Code != http.StatusOK || !strings.Contains(unpinned.Body.String(), `"unpinned":true`) {
		t.Fatalf("unpin = %d %s", unpinned.Code, unpinned.Body.String())
	}
}

func TestAdminSiteUnpinShadowsBaseFilePin(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	overlay := filepath.Join(dir, "operator.conf")
	writeAdminSiteFile(t, root, "domain root.example pin-seq 1\n")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{RootSitesFile: root, OperatorSitesFile: overlay}})
	unpinned := tokenAdminRequest(srv, http.MethodDelete, "/admin/sites/root.example/pin", "token", "")
	if unpinned.Code != http.StatusOK || !strings.Contains(unpinned.Body.String(), `"unpinned":true`) {
		t.Fatalf("unpin = %d %s", unpinned.Code, unpinned.Body.String())
	}
	raw, err := os.ReadFile(overlay)
	if err != nil || string(raw) != "domain root.example\n" {
		t.Fatalf("overlay = %q, %v", raw, err)
	}
}

func TestAdminSitesReportsPinConflict(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	writeAdminSiteFile(t, root, "domain first.example pin-seq 0\ndomain second.example pin-seq 1\n")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{RootSitesFile: root}})
	seen := make(map[string]bool)
	srv.SetAdminSitePinStatus(func(ctx context.Context, entry sitesfile.Entry) (string, string) {
		if ctx.Err() != nil {
			t.Fatal("request context was cancelled")
		}
		seen[entry.Value] = true
		return "", "conflict"
	})
	listed := tokenAdminRequest(srv, http.MethodGet, "/admin/sites", "token", "")
	if listed.Code != http.StatusOK || strings.Count(listed.Body.String(), `"resolution_status":"conflict"`) != 2 || !seen["first.example"] || !seen["second.example"] {
		t.Fatalf("site list = %d %s, seen %#v", listed.Code, listed.Body.String(), seen)
	}
}

func TestAdminSitePinRoutesRequireOperator(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	overlay := filepath.Join(dir, "overlay.conf")
	writeAdminSiteFile(t, root, "domain site.example\n")
	srv := NewServer(ServerConfig{AuthToken: "operator", Admin: AdminConfig{RootSitesFile: root, OperatorSitesFile: overlay}})
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/admin/sites/site.example/pin", strings.NewReader(`{"seq":0}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without operator credentials = %d %s", method, rec.Code, rec.Body.String())
		}
	}
}
