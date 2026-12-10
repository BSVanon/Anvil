package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/netguard"
)

func TestStorageDrainingRefusesNewWorkAndPublishesReadOnlyState(t *testing.T) {
	store, _ := newStorageTestStore(t, nil)
	srv := testServer(t)
	opts := store.Options()
	opts.Draining = true
	srv.SetStorage(store, opts)

	quote := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1,"retentionPeriod":60}`, nil)
	if _, code, _ := storageCodedError(t, quote); quote.Code != http.StatusOK || code != "ERR_STORAGE_DRAINING" {
		t.Fatalf("draining quote = %d %s", quote.Code, quote.Body.String())
	}
	manifest := manifestServices(t, srv)["storage"]
	if manifest["enabled"] != false || manifest["state"] != "draining" || manifest["upload"] != nil || manifest["renew"] != nil || manifest["download"] == nil {
		t.Fatalf("draining manifest = %#v", manifest)
	}
	status := storageRequest(t, srv, http.MethodGet, "/admin/storage", "", map[string]string{"Authorization": "Bearer test-token"})
	var body map[string]any
	if err := json.Unmarshal(status.Body.Bytes(), &body); status.Code != http.StatusOK || err != nil || body["draining"] != true || body["draining_reason"] != "setting" {
		t.Fatalf("draining status = %d %#v (%v)", status.Code, body, err)
	}

	srv.setStorageDraining(false)
	resumed := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1,"retentionPeriod":60}`, nil)
	if resumed.Code != http.StatusOK || resumed.Body.String() == quote.Body.String() {
		t.Fatalf("resumed quote = %d %s", resumed.Code, resumed.Body.String())
	}
}

func TestStorageDrainingSettingsPatchAppliesBeforeResponse(t *testing.T) {
	store, _ := newStorageTestStore(t, nil)
	settingsStore, _, _ := newAdminSettingsStore(t, nil, "", "")
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Settings = settingsStore
	})
	srv.SetStorage(store, store.Options())
	response := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "test-token", `{"set":{"storage.draining":true}}`)
	if response.Code != http.StatusOK || !srv.storageDraining() {
		t.Fatalf("draining patch = %d %s, draining=%v", response.Code, response.Body.String(), srv.storageDraining())
	}
	entry, err := settingsStore.Get("storage.draining")
	if err != nil || entry.Value != true {
		t.Fatalf("persisted draining = %#v (%v)", entry.Value, err)
	}
	if got := settings.Applies("storage.draining"); got != settings.AppliesNow {
		t.Fatalf("draining applies = %q, want now", got)
	}
}

func TestStorageDrainingDeleteBlockUnblockRemainAvailable(t *testing.T) {
	f := newStorageUploadFixture(t)
	first, _ := uploadStorageObjectAs(t, f, f.operator, []byte("delete while draining"), 60)
	secondData := []byte("block while draining")
	_, _ = uploadStorageObjectAs(t, f, f.operator, secondData, 60)
	f.srv.setStorageDraining(true)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": first.ID})
	if status != http.StatusOK || answer["objectID"] != first.ID {
		t.Fatalf("delete while draining = %d %#v", status, answer)
	}
	hash := sha256.Sum256(secondData)
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": hex.EncodeToString(hash[:]), "delete": true})
	if status != http.StatusOK || answer["deleted"] != float64(1) || !f.store.IsHashBlocked(hex.EncodeToString(hash[:])) {
		t.Fatalf("block/delete while draining = %d %#v", status, answer)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodDelete, "/admin/storage/blocklist/"+hex.EncodeToString(hash[:]), nil)
	if status != http.StatusOK || f.store.IsHashBlocked(hex.EncodeToString(hash[:])) {
		t.Fatalf("unblock while draining = %d %#v", status, answer)
	}
}

func TestStorageDrainingPullRefusesBeforeOutboundWork(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.srv.setStorageDraining(true)
	beforeWallet := f.wallet.createCalls.Load()
	hits := 0
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
		hits++
		return pullResponse(http.StatusOK, []byte("x"), 1), nil
	}))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/file", "sha256": strings.Repeat("0", 64), "retentionPeriod": 60,
	})
	if status != http.StatusForbidden || answer["code"] != "ERR_STORAGE_DRAINING" || hits != 0 || f.wallet.createCalls.Load() != beforeWallet {
		t.Fatalf("pull while draining = %d %#v hits=%d wallet=%d", status, answer, hits, f.wallet.createCalls.Load())
	}
}

func TestStorageDrainingOverlayPollAppliesAndResumes(t *testing.T) {
	store, _ := newStorageTestStore(t, nil)
	settingsStore, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Settings = settingsStore
		cfg.Admin.SettingsOverlayFile = filepath.Join(dataDir, settings.OverlayFileName)
	})
	srv.SetStorage(store, store.Options())
	if _, err := settingsStore.SetAssignment("storage.draining=true", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	refused := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1,"retentionPeriod":60}`, nil)
	if _, code, _ := storageCodedError(t, refused); !srv.storageDraining() || code != "ERR_STORAGE_DRAINING" {
		t.Fatalf("draining overlay did not apply: %s", refused.Body.String())
	}
	if _, err := settingsStore.SetAssignment("storage.draining=false", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	resumed := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1,"retentionPeriod":60}`, nil)
	if srv.storageDraining() || resumed.Code != http.StatusOK {
		t.Fatalf("draining overlay did not resume: %d %s", resumed.Code, resumed.Body.String())
	}
}

func TestStorageDrainingOverlayBadGenerationKeepsOneSnapshot(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	store, _ := newStorageTestStore(t, nil)
	settingsStore, _, dataDir := newAdminSettingsStore(t, []string{oldHex}, "", "")
	overlay := filepath.Join(dataDir, settings.OverlayFileName)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		Settings: settingsStore, SettingsOverlayFile: overlay, OperatorKeys: []string{oldHex},
	}})
	t.Cleanup(srv.Close)
	srv.SetStorage(store, store.Options())
	if _, err := settingsStore.SetAssignment("storage.draining=true", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	if !srv.storageDraining() {
		t.Fatal("valid draining generation did not apply")
	}
	if err := os.WriteFile(overlay, []byte("[storage]\ndraining = [\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	srv.PollAdminOperatorKeys()
	if !srv.storageDraining() {
		t.Fatal("bad overlay replaced live draining value")
	}
	if status, _ := directAdminFetch(t, directAdminClient(oldWallet, srv), http.MethodGet, "/admin/node", nil, nil); status != http.StatusOK {
		t.Fatalf("bad overlay replaced live operator keys: %d", status)
	}
}

// A store kept open only for owed files reports off once the last one
// expires; operator pull and block then answer disabled, like every other
// storage route, until the restart closes the store.
func TestStorageOffAfterLastOwedFileRefusesPullAndBlock(t *testing.T) {
	store, clock := newStorageTestStore(t, nil)
	putStorageFile(t, store, "", "text/plain", []byte("last owed file"), 60)
	srv := testServer(t)
	opts := store.Options()
	opts.Enabled = false
	srv.SetStorage(store, opts)
	if !srv.storageDraining() {
		t.Fatal("a disabled store holding a file should be draining")
	}
	clock.Advance(61 * time.Minute)
	if deleted, err := store.ExpireObjects(); err != nil || deleted != 1 || srv.storageDraining() {
		t.Fatalf("expiry = deleted %d err %v draining %v", deleted, err, srv.storageDraining())
	}
	auth := map[string]string{"Authorization": "Bearer test-token"}
	blocked := strings.Repeat("1", 64)
	pull := storageRequest(t, srv, http.MethodPost, "/admin/storage/pull",
		`{"sourceURL":"https://public.example/file","sha256":"`+strings.Repeat("0", 64)+`","retentionPeriod":60}`, auth)
	if _, code, _ := storageCodedError(t, pull); pull.Code != http.StatusNotFound || code != "ERR_STORAGE_DISABLED" {
		t.Fatalf("pull after last owed file = %d %s", pull.Code, pull.Body.String())
	}
	block := storageRequest(t, srv, http.MethodPost, "/admin/storage/blocklist", `{"sha256":"`+blocked+`"}`, auth)
	if _, code, _ := storageCodedError(t, block); block.Code != http.StatusNotFound || code != "ERR_STORAGE_DISABLED" || store.IsHashBlocked(blocked) {
		t.Fatalf("block after last owed file = %d %s", block.Code, block.Body.String())
	}
}
