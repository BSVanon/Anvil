package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/txsource"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type adminHandlerTransport struct{ handler http.Handler }

func (t adminHandlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

func directAdminFetch(t *testing.T, client *authhttp.AuthFetch, method, path string, payload any, headers map[string]string) (int, string) {
	status, body, _ := directAdminFetchResponse(t, client, method, path, payload, headers)
	return status, body
}

func directAdminFetchResponse(t *testing.T, client *authhttp.AuthFetch, method, path string, payload any, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	response, err := client.Fetch(context.Background(), "http://admin.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: method, Headers: headers, Body: body,
	})
	if err != nil {
		t.Fatalf("AuthFetch %s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(raw), response.Header.Clone()
}

func directAdminClient(wallet sdkwallet.Interface, srv *Server) *authhttp.AuthFetch {
	return authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
}

func TestRevokedMutationWaitingAtAdminLockCannotRestoreItself(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, _ := newKeyWallet(t)
	store, _, _ := newAdminSettingsStore(t, []string{oldHex}, "", "")
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: "rotation-token",
		Admin: AdminConfig{Settings: store, OperatorKeys: []string{oldHex}},
	})
	t.Cleanup(srv.Close)
	reached, release := make(chan struct{}), make(chan struct{})
	srv.admin.beforeAdminMu = func(request *http.Request) {
		if !srv.operatorTokenValid(request) {
			close(reached)
			<-release
		}
	}

	payload, err := json.Marshal(map[string]any{
		"set": map[string]any{"api.operator_keys": []string{oldHex}, "content.serve": "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	type mutationResult struct {
		status int
		err    error
	}
	result := make(chan mutationResult, 1)
	oldClient := directAdminClient(oldWallet, srv)
	go func() {
		response, fetchErr := oldClient.Fetch(context.Background(), "http://admin.invalid/admin/settings", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPatch, Headers: map[string]string{"Content-Type": "application/json"}, Body: payload,
		})
		if fetchErr != nil {
			result <- mutationResult{err: fetchErr}
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		result <- mutationResult{status: response.StatusCode}
	}()
	<-reached
	rotated := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "rotation-token", `{"set":{"api.operator_keys":["`+newHex+`"]}}`)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotation = %d %s", rotated.Code, rotated.Body.String())
	}
	close(release)
	mutation := <-result
	if mutation.err != nil {
		t.Fatal(mutation.err)
	}
	if mutation.status != http.StatusForbidden {
		t.Fatalf("held revoked mutation = %d, want 403", mutation.status)
	}
	operatorKeys, _ := store.Get("api.operator_keys")
	contentServe, _ := store.Get("content.serve")
	if got, _ := jsonStringSlice(operatorKeys.Value); len(got) != 1 || got[0] != newHex {
		t.Fatalf("revoked caller restored keys: %#v", operatorKeys.Value)
	}
	if contentServe.Value != "all" {
		t.Fatalf("revoked caller changed content.serve: %#v", contentServe.Value)
	}
}

func TestRevokedTxPutAfterBodyReadWritesNothing(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, _ := newKeyWallet(t)
	store, _, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: "rotation-token", Admin: AdminConfig{
		Settings: store, OperatorKeys: []string{oldHex},
		TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 1024,
	}})
	t.Cleanup(srv.Close)
	raw := adminTxTestRaw(23)
	txid := txsource.TxID(raw)
	reached, release := make(chan struct{}), make(chan struct{})
	srv.admin.beforeTxReauth = func(request *http.Request) {
		if request.URL.Path != "/admin/tx/"+txid {
			return
		}
		close(reached)
		<-release
	}
	type mutationResult struct {
		status int
		err    error
	}
	result := make(chan mutationResult, 1)
	oldClient := directAdminClient(oldWallet, srv)
	go func() {
		response, err := oldClient.Fetch(context.Background(), "http://admin.invalid/admin/tx/"+txid, &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPut, Headers: map[string]string{"Content-Type": "application/octet-stream"}, Body: raw,
		})
		if err != nil {
			result <- mutationResult{err: err}
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		result <- mutationResult{status: response.StatusCode}
	}()
	<-reached
	rotated := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "rotation-token", `{"set":{"api.operator_keys":["`+newHex+`"]}}`)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotation = %d %s", rotated.Code, rotated.Body.String())
	}
	close(release)
	got := <-result
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.status != http.StatusForbidden {
		t.Fatalf("revoked PUT after body read = %d, want 403", got.status)
	}
	if _, err := os.Stat(filepath.Join(folder, txid+".tx")); !os.IsNotExist(err) {
		t.Fatalf("revoked PUT wrote a transaction: %v", err)
	}
}

func TestCLIOverlayPollRevokesOperatorWithoutRestart(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, newWallet := newKeyWallet(t)
	_, spareHex, _ := newKeyWallet(t)
	store, _, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	overlayPath := filepath.Join(dataDir, settings.OverlayFileName)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		Settings: store, SettingsOverlayFile: overlayPath, OperatorKeys: []string{oldHex},
	}})
	t.Cleanup(srv.Close)
	oldClient, newClient := directAdminClient(oldWallet, srv), directAdminClient(newWallet, srv)
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("old key before CLI write = %d", status)
	}
	literal, _ := settings.TOMLLiteral([]string{newHex, spareHex})
	if _, err := store.SetAssignment("api.operator_keys="+literal, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusForbidden {
		t.Fatalf("old key after poll = %d, want 403", status)
	}
	if status, _ := directAdminFetch(t, newClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("new key after poll = %d, want 200", status)
	}
	if _, err := store.Unset("api.operator_keys", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("base key after CLI unset = %d, want 200", status)
	}
	if status, _ := directAdminFetch(t, newClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusForbidden {
		t.Fatalf("overlay key after CLI unset = %d, want 403", status)
	}

	if err := os.WriteFile(overlayPath, []byte("[api]\noperator_keys = [\n"), 0640); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("bad overlay replaced last good keys: %d", status)
	}
	status, body := directAdminFetch(t, oldClient, http.MethodGet, "/admin/doctor", nil, nil)
	var doctor struct {
		RuntimeWarnings []string `json:"runtime_warnings"`
	}
	if status != http.StatusOK {
		t.Fatalf("doctor with bad overlay = %d: %s", status, body)
	}
	if err := json.Unmarshal([]byte(body), &doctor); err != nil {
		t.Fatal(err)
	}
	if warnings := strings.Join(doctor.RuntimeWarnings, "\n"); !strings.Contains(warnings, "ignored invalid settings.toml") {
		t.Fatalf("parse warning not recorded: %q", warnings)
	}
	if err := os.WriteFile(overlayPath, []byte("[api]\noperator_keys = [\""+oldHex+"\"]\n"), 0640); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	status, body = directAdminFetch(t, oldClient, http.MethodGet, "/admin/doctor", nil, nil)
	doctor.RuntimeWarnings = nil
	if status != http.StatusOK {
		t.Fatalf("doctor after valid overlay = %d: %s", status, body)
	}
	if err := json.Unmarshal([]byte(body), &doctor); err != nil {
		t.Fatal(err)
	}
	if len(doctor.RuntimeWarnings) != 0 {
		t.Fatalf("runtime warnings after valid generation = %q, want none", doctor.RuntimeWarnings)
	}
}

func TestFirstOverlayPollReloadsGenerationChangedBeforeServerConstruction(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, newWallet := newKeyWallet(t)
	store, configPath, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	loaded, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	literal, err := settings.TOMLLiteral([]string{newHex})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetAssignment("api.operator_keys="+literal, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		Settings: store, SettingsOverlayFile: filepath.Join(dataDir, settings.OverlayFileName), OperatorKeys: loaded.API.OperatorKeys,
	}})
	t.Cleanup(srv.Close)
	oldClient, newClient := directAdminClient(oldWallet, srv), directAdminClient(newWallet, srv)
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("stale loaded key before first poll = %d, want 200", status)
	}
	srv.PollAdminOperatorKeys()
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusForbidden {
		t.Fatalf("old key after first poll = %d, want 403", status)
	}
	if status, _ := directAdminFetch(t, newClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("new key after first poll = %d, want 200", status)
	}
}
