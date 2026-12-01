package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestOverlayPollRevokesKeyAfterSameSizeSameMtimeRewrite(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, newWallet := newKeyWallet(t)
	_, spareHex, _ := newKeyWallet(t)
	store, _, dataDir := newAdminSettingsStore(t, []string{oldHex, spareHex}, "", "")
	overlayPath := filepath.Join(dataDir, settings.OverlayFileName)
	oldLiteral, err := settings.TOMLLiteral([]string{oldHex, spareHex})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetAssignment("api.operator_keys="+oldLiteral, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		Settings: store, SettingsOverlayFile: overlayPath, OperatorKeys: []string{oldHex, spareHex},
	}})
	t.Cleanup(srv.Close)
	srv.PollAdminOperatorKeys()
	info, err := os.Stat(overlayPath)
	if err != nil {
		t.Fatal(err)
	}
	newLiteral, err := settings.TOMLLiteral([]string{newHex, spareHex})
	if err != nil {
		t.Fatal(err)
	}
	newBody := []byte("[api]\noperator_keys = " + newLiteral + "\n")
	if int64(len(newBody)) != info.Size() {
		t.Fatalf("test rewrite size = %d, want original %d", len(newBody), info.Size())
	}
	if err := os.WriteFile(overlayPath, newBody, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(overlayPath, time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	oldClient, newClient := directAdminClient(oldWallet, srv), directAdminClient(newWallet, srv)
	if status, _ := directAdminFetch(t, oldClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusForbidden {
		t.Fatalf("removed operator key after same-stat rewrite = %d, want 403", status)
	}
	if status, _ := directAdminFetch(t, newClient, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("replacement operator key after same-stat rewrite = %d, want 200", status)
	}
}

func TestOverlayPollOversizeKeepsLastGoodKeys(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	store, _, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	overlayPath := filepath.Join(dataDir, settings.OverlayFileName)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		Settings: store, SettingsOverlayFile: overlayPath, OperatorKeys: []string{oldHex},
	}})
	t.Cleanup(srv.Close)
	if err := os.WriteFile(overlayPath, make([]byte, maxAdminOverlayBytes+1), 0o640); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	client := directAdminClient(oldWallet, srv)
	if status, _ := directAdminFetch(t, client, http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("oversize overlay replaced last good keys: %d", status)
	}
	if !srv.admin.hasOverlayWarning() {
		t.Fatal("oversize overlay did not record a warning")
	}
}
