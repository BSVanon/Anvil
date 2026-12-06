package api

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

func TestStorageBlocklistWriteFailureIsTheFixed500NotInvalidHash(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory the process cannot write")
	}
	f := newStorageUploadFixture(t)
	dir := f.store.Options().Dir
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	hash := strings.Repeat("e5", 32)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": hash})
	if status != http.StatusInternalServerError || answer["code"] != "ERR_INTERNAL" || answer["description"] != "An internal error has occurred." {
		t.Fatalf("block with a write failure = %d %#v", status, answer)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodDelete, "/admin/storage/blocklist/"+hash, nil)
	if status != http.StatusInternalServerError {
		t.Fatalf("unblock with a write failure = %d %#v, want the fixed 500", status, answer)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": "not-a-hash"})
	if status != http.StatusBadRequest || answer["code"] != "ERR_INVALID_HASH" {
		t.Fatalf("a malformed hash = %d %#v, want 400 ERR_INVALID_HASH", status, answer)
	}
}

func TestStorageBlocklistLoadErrorRefusesBlockAndUnblockWithRepair(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.store.SetAdvertiser(nil)
	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	good, other := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	if err := os.WriteFile(filepath.Join(opts.Dir, "hash-blocklist"), []byte(good+"\ncorrupt\n"+other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	f.store = reopened
	f.srv.SetStorage(reopened, opts)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": other})
	desc, _ := answer["description"].(string)
	if status != http.StatusServiceUnavailable || !strings.Contains(desc, "fix or remove the file and restart") {
		t.Fatalf("block with a load error = %d %#v", status, answer)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodDelete, "/admin/storage/blocklist/"+good, nil)
	desc, _ = answer["description"].(string)
	if status != http.StatusServiceUnavailable || !strings.Contains(desc, "fix or remove the file and restart") {
		t.Fatalf("unblock with a load error = %d %#v", status, answer)
	}
}
