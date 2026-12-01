package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
)

func TestGatewaySitePinCLIAndAPIParity(t *testing.T) {
	dir := t.TempDir()
	origin := strings.Repeat("a", 64) + "_0"
	root := filepath.Join(dir, "root.conf")
	registration := filepath.Join(dir, "registration.conf")
	cliOverlay := filepath.Join(dir, "cli.conf")
	apiOverlay := filepath.Join(dir, "api.conf")
	for _, path := range []string{root, registration} {
		if err := os.WriteFile(path, []byte("origin "+origin+"\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{
		RootSitesFile: root, OperatorSitesFile: apiOverlay, RegistrationSitesFile: registration,
	}})
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Anvil-Auth", "token")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	listJSON := func(overlay string) any {
		t.Helper()
		out := captureStdout(t, func() { gatewaySiteListJSON(root, registration, overlay) })
		var value any
		if err := json.Unmarshal([]byte(out), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	listText := func(overlay string) string {
		t.Helper()
		return captureStdout(t, func() { gatewaySiteList(root, registration, overlay) })
	}
	apiList := func() any {
		t.Helper()
		rec := call(http.MethodGet, "/admin/sites", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("API list = %d %s", rec.Code, rec.Body.String())
		}
		var value any
		if err := json.Unmarshal(rec.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	assertParity := func(phase string) {
		t.Helper()
		cliFile, err := os.ReadFile(cliOverlay)
		if err != nil {
			t.Fatal(err)
		}
		apiFile, err := os.ReadFile(apiOverlay)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(cliFile, apiFile) {
			t.Fatalf("%s overlay differs: CLI %q API %q", phase, cliFile, apiFile)
		}
		if cli, route := listJSON(cliOverlay), apiList(); !reflect.DeepEqual(cli, route) {
			t.Fatalf("%s JSON list differs: CLI %#v API %#v", phase, cli, route)
		}
		if cli, apiText := listText(cliOverlay), listText(apiOverlay); cli != apiText {
			t.Fatalf("%s text list differs: CLI %q API %q", phase, cli, apiText)
		}
	}

	_ = captureStdout(t, func() { gatewaySitePin(root, registration, cliOverlay, []string{origin}, 0, "") })
	if rec := call(http.MethodPut, "/admin/sites/"+origin+"/pin", `{"seq":0}`); rec.Code != http.StatusOK {
		t.Fatalf("API pin = %d %s", rec.Code, rec.Body.String())
	}
	assertParity("pin")
	_ = captureStdout(t, func() { gatewaySiteUnpin(root, registration, cliOverlay, []string{origin}) })
	if rec := call(http.MethodDelete, "/admin/sites/"+origin+"/pin", ""); rec.Code != http.StatusOK {
		t.Fatalf("API unpin = %d %s", rec.Code, rec.Body.String())
	}
	assertParity("unpin")
}
