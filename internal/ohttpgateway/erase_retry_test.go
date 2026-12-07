package ohttpgateway

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ohttp "github.com/chris-wood/ohttp-go"
)

func TestFailedExpiredKeyEraseIsRetriedAndNeverListedOrUsed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory the process cannot write")
	}
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	gateway, err := Open(dir, Options{Grace: time.Minute, PerMinute: 10, Now: func() time.Time { return now }, Random: deterministicRandom(1, 2)})
	if err != nil {
		t.Fatal(err)
	}
	oldClient := ohttp.NewDefaultClient(firstConfig(t, gateway.Configs()))
	oldRequest, _, err := oldClient.EncapsulateRequest([]byte("old key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.Rotate(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if status := gateway.Status(); status.PreviousID != nil {
		t.Fatalf("Status lists an expired previous key: %+v", status)
	}
	if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expired previous key with a failed erase = %v, want ErrUnknownKey", err)
	}
	keyPath := filepath.Join(dir, keyFileName)
	raw, err := os.ReadFile(keyPath)
	if err != nil || !strings.Contains(string(raw), "previous") {
		t.Fatalf("the failed erase should leave the file as it was: %s err=%v", raw, err)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retry = %v, want ErrUnknownKey", err)
	}
	raw, err = os.ReadFile(keyPath)
	if err != nil || strings.Contains(string(raw), "previous") {
		t.Fatalf("the expired key was not erased by the retry: %s err=%v", raw, err)
	}
}
