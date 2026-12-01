package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func TestAdminTxRoutesRejectBRC31NonOperator(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 1024,
	}})
	t.Cleanup(srv.Close)
	client := directAdminClient(nonOperatorWallet, srv)
	for _, test := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/admin/tx/" + strings.Repeat("0", 64)},
		{http.MethodPost, "/admin/tx"},
		{http.MethodGet, "/admin/tx/" + strings.Repeat("0", 64)},
		{http.MethodGet, "/admin/tx"},
	} {
		status, _ := directAdminFetch(t, client, test.method, test.path, nil, nil)
		if status != http.StatusForbidden {
			t.Fatalf("%s %s = %d, want 403", test.method, test.path, status)
		}
	}
}

func TestAdminTxListRejectsInvalidQueryValues(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	for _, path := range []string{
		"/admin/tx?limit=-1",
		"/admin/tx?limit=abc",
		"/admin/tx?limit=1001",
		"/admin/tx?after=not-hex",
	} {
		response := tokenAdminRequest(srv, http.MethodGet, path, "token", "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400: %s", path, response.Code, response.Body.String())
		}
	}
}

func TestAdminTxPutOnlyInvalidAndMismatchStatuses(t *testing.T) {
	srv, folder := newAdminTxServer(t, "token", 1024)
	raw := adminTxTestRaw(51)
	mismatchID := txsource.TxID(adminTxTestRaw(52))
	for _, test := range []struct {
		name   string
		txid   string
		status txsource.ResultStatus
	}{
		{name: "bad path txid", txid: "not-a-txid", status: txsource.StatusInvalid},
		{name: "mismatch", txid: mismatchID, status: txsource.StatusMismatch},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := tokenAdminRequest(srv, http.MethodPut, "/admin/tx/"+test.txid, "token", string(raw))
			if response.Code != http.StatusOK || !containsTxStatus(t, response.Body.Bytes(), test.status) {
				t.Fatalf("PUT = %d %s, want %s", response.Code, response.Body.String(), test.status)
			}
		})
	}
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) != 0 {
		t.Fatalf("refused PUTs left files: %v, %v", entries, err)
	}
}

func TestAdminTxPostRejectsInvalidJSONShapes(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	for _, body := range []string{
		`{"other":[]}`,
		`{"txs":[],"other":[]}`,
		`{"txs":[1]}`,
		`{"txs":[]} true`,
	} {
		response := tokenAdminRequest(srv, http.MethodPost, "/admin/tx", "token", body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("POST %s = %d, want 400: %s", body, response.Code, response.Body.String())
		}
	}
}
