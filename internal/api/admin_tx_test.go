package api

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func adminTxTestRaw(lockTime uint32) []byte {
	tx := transaction.NewTransaction()
	tx.LockTime = lockTime
	return tx.Bytes()
}

func newAdminTxServer(t *testing.T, token string, maxBytes int64) (*Server, string) {
	t.Helper()
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	return NewServer(ServerConfig{AuthToken: token, TxFolder: txsource.NewFolderSource(folder, maxBytes, nil), Admin: AdminConfig{
		TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: maxBytes,
	}}), folder
}

func TestAdminTxPutServesScopedContentOnNextRequest(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	srv.ContentServer().SetServePolicy(content.ServeScoped, adminTxScope{})
	tx := transaction.NewTransaction()
	locking := script.Script{0x00, 0x63, 0x03, 'o', 'r', 'd', 0x51, 0x0a, 't', 'e', 'x', 't', '/', 'p', 'l', 'a', 'i', 'n', 0x00, 0x05, 'h', 'e', 'l', 'l', 'o', 0x68}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	raw := tx.Bytes()
	txid := txsource.TxID(raw)
	if put := tokenAdminRequest(srv, http.MethodPut, "/admin/tx/"+txid, "token", string(raw)); put.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	contentResponse := tokenAdminRequest(srv, http.MethodGet, "/content/"+txid+"_0", "token", "")
	if contentResponse.Code != http.StatusOK || contentResponse.Body.String() != "hello" {
		t.Fatalf("served content = %d %q", contentResponse.Code, contentResponse.Body.String())
	}
}

type adminTxScope struct{}

func (adminTxScope) Has(string) bool       { return false }
func (adminTxScope) HasOrigin(string) bool { return false }
func (adminTxScope) Status() content.IndexStatus {
	return content.IndexStatus{Warm: true}
}

func TestAdminTxRoutes(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	raw := adminTxTestRaw(1)
	txid := txsource.TxID(raw)

	put := tokenAdminRequest(srv, http.MethodPut, "/admin/tx/"+txid, "token", string(raw))
	if put.Code != http.StatusOK || !containsTxStatus(t, put.Body.Bytes(), txsource.StatusWritten) {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	check := tokenAdminRequest(srv, http.MethodGet, "/admin/tx/"+txid, "token", "")
	if check.Code != http.StatusOK || !containsTxCheck(t, check.Body.Bytes()) {
		t.Fatalf("GET check = %d %s", check.Code, check.Body.String())
	}
	list := tokenAdminRequest(srv, http.MethodGet, "/admin/tx?limit=1", "token", "")
	if list.Code != http.StatusOK || !containsTxEntry(t, list.Body.Bytes(), txid) {
		t.Fatalf("GET list = %d %s", list.Code, list.Body.String())
	}

	second := adminTxTestRaw(2)
	body := `{"txs":["` + hex.EncodeToString(second) + `"]}`
	post := tokenAdminRequest(srv, http.MethodPost, "/admin/tx", "token", body)
	if post.Code != http.StatusOK || !containsTxStatus(t, post.Body.Bytes(), txsource.StatusWritten) {
		t.Fatalf("POST = %d %s", post.Code, post.Body.String())
	}
	if got := tokenAdminRequest(srv, http.MethodPost, "/admin/tx", "token", `{"txs":["zz"]}`); got.Code != http.StatusBadRequest {
		t.Fatalf("bad hex = %d %s", got.Code, got.Body.String())
	}
	if got := tokenAdminRequest(srv, http.MethodPost, "/admin/tx", "token", `{`); got.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d %s", got.Code, got.Body.String())
	}
	if got := tokenAdminRequest(srv, http.MethodGet, "/admin/tx/not-a-txid", "token", ""); got.Code != http.StatusBadRequest {
		t.Fatalf("bad check id = %d %s", got.Code, got.Body.String())
	}
}

func TestAdminTxConfigurationAndAuthorization(t *testing.T) {
	off := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TxFolderMaxBytes: 1024}})
	if got := tokenAdminRequest(off, http.MethodGet, "/admin/tx", "token", ""); got.Code != http.StatusConflict {
		t.Fatalf("unconfigured = %d %s", got.Code, got.Body.String())
	}

	dataDir := t.TempDir()
	outside := t.TempDir()
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		TxFolder: outside, DataDir: dataDir, TxFolderMaxBytes: 1024,
	}})
	if got := tokenAdminRequest(srv, http.MethodGet, "/admin/tx", "token", ""); got.Code != http.StatusConflict || strings.Contains(got.Body.String(), outside) {
		t.Fatalf("outside = %d %s", got.Code, got.Body.String())
	}
	unauthenticated := tokenAdminRequest(srv, http.MethodGet, "/admin/tx", "", "")
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", unauthenticated.Code)
	}
}

func containsTxStatus(t *testing.T, raw []byte, status txsource.ResultStatus) bool {
	t.Helper()
	var results []txsource.PutResult
	return json.Unmarshal(raw, &results) == nil && len(results) > 0 && results[0].Status == status ||
		func() bool {
			var result txsource.PutResult
			return json.Unmarshal(raw, &result) == nil && result.Status == status
		}()
}

func containsTxCheck(t *testing.T, raw []byte) bool {
	t.Helper()
	var result txsource.CheckResult
	return json.Unmarshal(raw, &result) == nil && result.Exists && result.Verified
}

func containsTxEntry(t *testing.T, raw []byte, txid string) bool {
	t.Helper()
	var entries []txsource.FolderEntry
	return json.Unmarshal(raw, &entries) == nil && len(entries) == 1 && entries[0].TxID == txid && entries[0].Verified
}
