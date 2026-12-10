package main

import (
	"bytes"
	"crypto/sha256"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

// `anvil storage status` and `anvil storage files` give exactly what GET
// /admin/storage and GET /admin/storage/files give, read from a live node.
func TestStorageCLIMatchesAdminRoutes(t *testing.T) {
	const token = "storage-cli-operator-token"
	root := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	store, err := storage.Open(storage.Options{
		Dir: filepath.Join(root, "data", storage.DirName), Enabled: true,
		MaxBytes: 10 << 20, MinFreeBytes: 1 << 30, MaxObjectBytes: 1 << 20, MinRetentionMinutes: 60, MaxRetentionMinutes: 600,
		PricePerGBMonthSats: 100000, Now: func() time.Time { return now }, FreeBytes: func(string) (int64, error) { return 50 << 30, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	res, err := store.Reserve(5, 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := store.Put(res.ID, strings.NewReader("hello"), storage.PutMeta{Uploader: "02aa", MimeType: "text/plain", RetentionMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(api.ServerConfig{AuthToken: token})
	t.Cleanup(srv.Close)
	srv.SetStorage(store, store.Options())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	configPath := filepath.Join(root, "anvil.toml")
	body := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	for sub, path := range map[string]string{"status": "/admin/storage", "files": "/admin/storage/files"} {
		cli := cliJSONValue(t, func() { cmdStorage([]string{sub, "-json", "-config", configPath}) })
		if route := adminRouteValue(t, srv, token, path); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route %s != storage %s\nroute: %#v\nCLI: %#v", path, sub, route, cli)
		}
	}
	status, _, err := runStorage([]string{"status", "-config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	printStorageResult(&text, status)
	assertContainsAll(t, "status text", text.String(), []string{
		"storage:   on", "cap:       10.0M (10485760 bytes)", "used:      5B (5 bytes)", "free disk: 50.0G",
		"floor:     1.0G", "max file:  1.0M", "retention: 60 to 600 minutes", "price:     100000 sats per GB-month",
		"files:     1", "pending adverts: 0",
	})
	draining := store.Options()
	draining.Draining = true
	srv.SetStorage(store, draining)
	drainingCLI, _, err := runStorage([]string{"status", "-config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	if route := adminRouteValue(t, srv, token, "/admin/storage"); !reflect.DeepEqual(route, drainingCLI) {
		t.Fatalf("draining route != CLI\nroute: %#v\nCLI: %#v", route, drainingCLI)
	}
	text.Reset()
	printStorageResult(&text, drainingCLI)
	assertContainsAll(t, "draining status text", text.String(), []string{
		"storage:   draining", "reason:    setting", "last expiry: ", "files:     1",
	})
	files, _, err := runStorage([]string{"files", "-config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	text.Reset()
	printStorageResult(&text, files)
	sum := sha256.Sum256([]byte("hello"))
	uhrpURL, err := sdkstorage.GetURLForHash(sum[:])
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "files text", text.String(), []string{obj.ID, "text/plain live", "uploader=02aa", uhrpURL})

	for _, args := range [][]string{nil, {"delete"}, {"status", "extra"}} {
		if _, _, err := runStorage(args); err == nil || !strings.Contains(err.Error(), "usage: anvil storage") {
			t.Fatalf("runStorage(%v) = %v, want usage", args, err)
		}
	}
}

// expectCommandExit runs fn and reports whether it ended with fatal.
func expectCommandExit(t *testing.T, fn func()) (exited bool) {
	t.Helper()
	oldExit := commandExit
	commandExit = func(int) { panic("storage test command exit") }
	t.Cleanup(func() { commandExit = oldExit })
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered != "storage test command exit" {
				panic(recovered)
			}
			exited = true
		}
	}()
	captureStdout(t, fn)
	return false
}

// `anvil config set` refuses a storage cap the data dir's disk cannot hold
// while storage is on, and takes one it can.
func TestStorageConfigSetRefusesCapOverDisk(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "anvil.toml")
	if err := os.WriteFile(configPath, []byte("[node]\ndata_dir = \""+dataDir+"\"\npublic_url = \"https://node.invalid\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(assignment string) bool {
		return expectCommandExit(t, func() { cmdConfig([]string{"set", "-config", configPath, assignment}) })
	}
	const huge = "storage.max_bytes=562949953421312" // 512 TiB
	if set(huge) {
		t.Fatal("a cap with storage off was refused")
	}
	if !set("storage.enabled=true") {
		t.Fatal("enabling storage with a cap over the disk was accepted")
	}
	if !set("storage.enabled=true") {
		t.Fatal("refusal is not stable")
	}
	if set("storage.max_bytes=1048576") || set("storage.enabled=true") {
		t.Fatal("a cap the disk can hold was refused")
	}
	if !set(huge) {
		t.Fatal("raising the cap over the disk with storage on was accepted")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Storage.Enabled || cfg.Storage.MaxBytes != 1<<20 {
		t.Fatalf("effective storage = %+v, want on with the 1 MiB cap", cfg.Storage)
	}
}

// `anvil deploy --set` takes storage settings unattended, and refuses a cap
// over the disk or storage on without a cap before anything is written.
func TestDeploySetStorageCheckedAgainstDisk(t *testing.T) {
	dir := t.TempDir()
	resolve := func(assignments ...string) (deployPlan, error) {
		return resolveDeployPlan("standard", "a", dir, filepath.Join(dir, "data"), dir, "", "node", "https://node.invalid", "", gatewayDeployArgs{}, assignments)
	}
	plan, err := resolve("storage.enabled=true", "storage.max_bytes=1048576", "storage.max_object_bytes=4096")
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "planned config", plan.configContent, []string{"[storage]", "enabled = true", "max_bytes = 1048576", "max_object_bytes = 4096"})
	if _, err := resolve("storage.enabled=true", "storage.max_bytes=562949953421312"); err == nil || !strings.Contains(err.Error(), "more than this disk can hold") {
		t.Fatalf("cap over the disk: %v", err)
	}
	if _, err := resolve("storage.enabled=true"); err == nil || !strings.Contains(err.Error(), "storage.max_bytes must be set") {
		t.Fatalf("storage on without a cap: %v", err)
	}
	if _, err := resolveDeployPlan("standard", "a", dir, filepath.Join(dir, "missing-url-data"), dir, "", "node", "", "", gatewayDeployArgs{}, []string{"storage.enabled=true", "storage.max_bytes=1048576"}); err == nil || !strings.Contains(err.Error(), "node.public_url") {
		t.Fatalf("storage on without public HTTPS URL: %v", err)
	}
}

func TestStorageConfigSetRequiresHTTPSPublicURL(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "anvil.toml")
	if err := os.WriteFile(configPath, []byte("[node]\ndata_dir = \""+dataDir+"\"\n[storage]\nmax_bytes = 1048576\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(assignment string) bool {
		return expectCommandExit(t, func() { cmdConfig([]string{"set", "-config", configPath, assignment}) })
	}
	if !set("storage.enabled=true") {
		t.Fatal("storage enabled without node.public_url")
	}
	if set(`node.public_url="http://node.invalid"`) || !set("storage.enabled=true") {
		t.Fatal("non-HTTPS public URL did not remain refused")
	}
	if set(`node.public_url="https://node.invalid"`) || set("storage.enabled=true") {
		t.Fatal("valid HTTPS public URL did not permit storage")
	}
	if !set(`node.public_url=""`) {
		t.Fatal("enabled storage allowed its public URL to be removed")
	}
}
