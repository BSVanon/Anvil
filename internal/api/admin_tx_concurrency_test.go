package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/txsource"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

type adminTxAsyncResponse struct {
	status int
	body   []byte
	err    error
}

func TestAdminTxRevocationStopsBatchAtNextItem(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, _ := newKeyWallet(t)
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		OperatorKeys: []string{oldHex}, TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 1024,
	}})
	t.Cleanup(srv.Close)
	boundary, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv.admin.beforeTxStop = func(*http.Request) {
		once.Do(func() { close(boundary) })
		<-release
	}
	first, second := adminTxTestRaw(41), adminTxTestRaw(42)
	payload := []byte(`{"txs":["` + hex.EncodeToString(first) + `","` + hex.EncodeToString(second) + `"]}`)
	result := make(chan adminTxAsyncResponse, 1)
	client := directAdminClient(oldWallet, srv)
	go func() {
		response, err := client.Fetch(context.Background(), "http://admin.invalid/admin/tx", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: payload,
		})
		if err != nil {
			result <- adminTxAsyncResponse{err: err}
			return
		}
		defer response.Body.Close()
		body, readErr := io.ReadAll(response.Body)
		result <- adminTxAsyncResponse{status: response.StatusCode, body: body, err: readErr}
	}()
	select {
	case <-boundary:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("batch did not reach its first item boundary")
	}
	srv.admin.replaceOperatorKeys([]string{newHex})
	close(release)
	got := <-result
	if got.err != nil || got.status != http.StatusForbidden {
		t.Fatalf("revoked batch = %d, %v: %s", got.status, got.err, got.body)
	}
	var stopped adminTxStoppedResponse
	if err := json.Unmarshal(got.body, &stopped); err != nil {
		t.Fatal(err)
	}
	if stopped.Error != "forbidden" || len(stopped.Results) != 1 || stopped.Results[0].TxID != txsource.TxID(first) {
		t.Fatalf("stopped response = %#v, want first result only", stopped)
	}
	if _, err := os.Stat(filepath.Join(folder, txsource.TxID(first)+".tx")); err != nil {
		t.Fatalf("processed first item is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, txsource.TxID(second)+".tx")); !os.IsNotExist(err) {
		t.Fatalf("second item crossed revocation boundary: %v", err)
	}
}

func TestAdminTxKeyPollCompletesDuringSlowDirectorySync(t *testing.T) {
	_, oldHex, _ := newKeyWallet(t)
	_, newHex, _ := newKeyWallet(t)
	store, _, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		Settings: store, SettingsOverlayFile: filepath.Join(dataDir, settings.OverlayFileName), OperatorKeys: []string{oldHex},
		TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 1024,
	}})
	syncStarted, releaseSync := make(chan struct{}), make(chan struct{})
	srv.admin.txSyncDir = func(string) error {
		close(syncStarted)
		<-releaseSync
		return nil
	}
	raw := adminTxTestRaw(43)
	writeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		writeDone <- tokenAdminRequest(srv, http.MethodPut, "/admin/tx/"+txsource.TxID(raw), "token", string(raw))
	}()
	<-syncStarted
	if _, err := store.SetAssignment(`api.operator_keys=["`+newHex+`"]`, settings.OverlayLayer); err != nil {
		close(releaseSync)
		t.Fatal(err)
	}
	pollDone := make(chan struct{})
	go func() {
		srv.PollAdminOperatorKeys()
		close(pollDone)
	}()
	select {
	case <-pollDone:
	case <-time.After(2 * time.Second):
		close(releaseSync)
		t.Fatal("operator-key poll was stalled by a transaction write")
	}
	if !srv.admin.hasKey(newHex) || srv.admin.hasKey(oldHex) {
		close(releaseSync)
		t.Fatal("operator-key poll did not publish the new snapshot")
	}
	close(releaseSync)
	if response := <-writeDone; response.Code != http.StatusOK {
		t.Fatalf("transaction write = %d: %s", response.Code, response.Body.String())
	}
}

type adminTxSlotProbeReader struct {
	body     *bytes.Reader
	slot     chan struct{}
	observed chan bool
	once     sync.Once
}

func (r *adminTxSlotProbeReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		held := true
		select {
		case r.slot <- struct{}{}:
			held = false
			<-r.slot
		default:
		}
		r.observed <- held
	})
	return r.body.Read(p)
}

func TestAdminTxWriteSlotIsHeldBeforeBodyRead(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	raw := adminTxTestRaw(44)
	observed := make(chan bool, 1)
	body := &adminTxSlotProbeReader{body: bytes.NewReader(raw), slot: srv.admin.txWriteSlot, observed: observed}
	request := httptest.NewRequest(http.MethodPut, "/admin/tx/"+txsource.TxID(raw), body)
	request.Header.Set("X-Anvil-Auth", "token")
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", response.Code, response.Body.String())
	}
	if held := <-observed; !held {
		t.Fatal("request body was read before the transaction-write slot was acquired")
	}
}

type adminTxBlockingReader struct {
	body    *bytes.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *adminTxBlockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	return r.body.Read(p)
}

func TestAdminTxConcurrentWritesReturnTooManyRequests(t *testing.T) {
	srv, _ := newAdminTxServer(t, "token", 1024)
	raw := adminTxTestRaw(45)
	started, release := make(chan struct{}), make(chan struct{})
	firstBody := &adminTxBlockingReader{body: bytes.NewReader(raw), started: started, release: release}
	firstRequest := httptest.NewRequest(http.MethodPut, "/admin/tx/"+txsource.TxID(raw), firstBody)
	firstRequest.Header.Set("X-Anvil-Auth", "token")
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, firstRequest)
		firstDone <- response
	}()
	<-started
	second := tokenAdminRequest(srv, http.MethodPost, "/admin/tx", "token", `{"txs":[]}`)
	if second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") != "5" {
		t.Fatalf("concurrent POST = %d, Retry-After %q: %s", second.Code, second.Header().Get("Retry-After"), second.Body.String())
	}
	close(release)
	if first := <-firstDone; first.Code != http.StatusOK {
		t.Fatalf("first PUT = %d: %s", first.Code, first.Body.String())
	}
}
