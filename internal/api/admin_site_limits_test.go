package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestAdminSiteLimitsValidationAndDelete(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	limitsPath := filepath.Join(dir, "limits.conf")
	writeAdminSiteFile(t, root, "domain site.example\n")
	reloads := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{RootSitesFile: root, SiteLimitsFile: limitsPath}})
	srv.SetAdminSiteReload(func() { reloads++ })
	call := func(method, entry, body string) int {
		return tokenAdminRequest(srv, method, "/admin/sites/"+entry+"/scope-limits", "token", body).Code
	}
	if got := call(http.MethodPut, "unknown.example", `{"max_depth":4}`); got != http.StatusNotFound {
		t.Fatalf("unknown PUT = %d", got)
	}
	for _, body := range []string{
		`{}`,
		`{"max_depth":0}`, `{"max_outpoints":99}`, `{"max_bytes":1048575}`,
		`{"max_depth":17}`, `{"max_outpoints":200001}`, `{"max_bytes":1073741825}`,
	} {
		if got := call(http.MethodPut, "site.example", body); got != http.StatusBadRequest {
			t.Fatalf("PUT %s = %d", body, got)
		}
	}
	if got := call(http.MethodDelete, "site.example", ""); got != http.StatusNotFound {
		t.Fatalf("missing DELETE = %d", got)
	}
	if got := call(http.MethodPut, "site.example", `{"max_depth":8,"max_outpoints":5000}`); got != http.StatusOK {
		t.Fatalf("valid PUT = %d", got)
	}
	stored, err := gateway.ReadSiteLimits(limitsPath)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := sitesfile.ParseEntry("site.example")
	var found gateway.SiteScopeLimits
	for key, value := range stored {
		if strings.Contains(key, entry.Value) {
			found = value
		}
	}
	if found.MaxDepth == nil || *found.MaxDepth != 8 || found.MaxOutpoints == nil || *found.MaxOutpoints != 5000 || reloads != 1 {
		t.Fatalf("stored = %#v, reloads = %d", found, reloads)
	}
	if got := call(http.MethodDelete, "site.example", ""); got != http.StatusOK || reloads != 2 {
		t.Fatalf("DELETE = %d, reloads = %d", got, reloads)
	}
}

func TestAdminSiteLimitsMalformedFileResponseDoesNotEchoContent(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	limitsPath := filepath.Join(dir, "limits.conf")
	writeAdminSiteFile(t, root, "domain site.example\n")
	const privateMarker = "raw-private-marker-must-not-escape"
	if err := os.WriteFile(limitsPath, []byte("domain site.example "+privateMarker+" 1\n"), 0640); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{RootSitesFile: root, SiteLimitsFile: limitsPath}})
	rec := tokenAdminRequest(srv, http.MethodPut, "/admin/sites/site.example/scope-limits", "token", `{"max_depth":4}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), privateMarker) || len(rec.Body.String()) > 128 {
		t.Fatalf("public response exposed file content: %q", rec.Body.String())
	}
}
