package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

type repeatedAdminBody byte

func (b repeatedAdminBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestEveryAdminBodyRouteRejectsOversizeBody(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		Settings: store, RootSitesFile: filepath.Join(dataDir, "root.conf"),
		OperatorSitesFile: filepath.Join(dataDir, "operator.conf"), RegistrationSitesFile: filepath.Join(dataDir, "registrations.conf"),
		TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 64,
	}})
	srv.SetSidecars(sidecar.New(dataDir, nil))
	oversize := `"` + strings.Repeat("x", maxAdminJSONBody+1)
	for _, test := range []struct {
		name   string
		method string
		path   string
	}{
		{"settings patch", http.MethodPatch, "/admin/settings"},
		{"sidecar add", http.MethodPost, "/admin/sidecars"},
		{"sidecar set", http.MethodPut, "/admin/sidecars/worker"},
		{"sidecar remove", http.MethodDelete, "/admin/sidecars/worker"},
		{"site add", http.MethodPost, "/admin/sites"},
		{"site remove", http.MethodDelete, "/admin/sites/oversize.invalid"},
		{"site pin", http.MethodPut, "/admin/sites/oversize.invalid/pin"},
		{"site unpin", http.MethodDelete, "/admin/sites/oversize.invalid/pin"},
		{"peer add", http.MethodPost, "/admin/peers"},
		{"peer remove", http.MethodDelete, "/admin/peers"},
		{"peer remove by identity", http.MethodDelete, "/admin/peers/" + strings.Repeat("0", 66)},
		{"restart", http.MethodPost, "/admin/restart"},
		{"OHTTP rotate", http.MethodPost, "/admin/ohttp/rotate"},
		{"transaction put", http.MethodPut, "/admin/tx/" + strings.Repeat("0", 64)},
		{"transaction batch", http.MethodPost, "/admin/tx"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := io.Reader(strings.NewReader(oversize))
			if test.name == "transaction batch" {
				body = io.MultiReader(strings.NewReader(`{"txs":["`), io.LimitReader(repeatedAdminBody('0'), maxAdminTxBatchBody+1))
			}
			request := httptest.NewRequest(test.method, test.path, body)
			request.Header.Set("X-Anvil-Auth", "token")
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
		})
	}
}
