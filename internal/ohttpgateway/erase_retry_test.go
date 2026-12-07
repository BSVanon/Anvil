package ohttpgateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ohttp "github.com/chris-wood/ohttp-go"
)

func TestFailedExpiredKeyEraseIsRetriedAndNeverListedOrUsed(t *testing.T) {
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

	// Set the key file aside and put a non-empty directory in its place: the
	// erase's final rename fails, for any user.
	keyPath := filepath.Join(dir, keyFileName)
	if err := os.Rename(keyPath, keyPath+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(keyPath, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if status := gateway.Status(); status.PreviousID != nil {
		t.Fatalf("Status lists an expired previous key: %+v", status)
	}
	if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expired previous key with a failed erase = %v, want ErrUnknownKey", err)
	}
	raw, err := os.ReadFile(keyPath + ".saved")
	if err != nil || !strings.Contains(string(raw), "previous") {
		t.Fatalf("the failed erase should leave the file as it was: %s err=%v", raw, err)
	}

	if err := os.RemoveAll(keyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(keyPath+".saved", keyPath); err != nil {
		t.Fatal(err)
	}
	// Within the minute after the failure no further erase is attempted, even
	// though the write would now succeed.
	if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("call within the minute = %v, want ErrUnknownKey", err)
	}
	raw, err = os.ReadFile(keyPath)
	if err != nil || !strings.Contains(string(raw), "previous") {
		t.Fatalf("an erase was attempted again within the minute: %s err=%v", raw, err)
	}
	now = now.Add(time.Minute)
	if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retry = %v, want ErrUnknownKey", err)
	}
	raw, err = os.ReadFile(keyPath)
	if err != nil || strings.Contains(string(raw), "previous") {
		t.Fatalf("the expired key was not erased by the retry: %s err=%v", raw, err)
	}
}
