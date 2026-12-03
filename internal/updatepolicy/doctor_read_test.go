//go:build linux || darwin

package updatepolicy

import (
	"os"
	"testing"
	"time"
)

func TestDoctorReadsDaemonDesiredStateWithoutChangingIt(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	enabled := true
	written, err := UpdateDesired(dataDir, &enabled, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	read, reason, err := ReadDaemonDesired(dataDir, now)
	if err != nil || reason != ReasonValid || read != written {
		t.Fatalf("read=%+v reason=%q err=%v, want %+v/%q", read, reason, err, written, ReasonValid)
	}
	missingDir := t.TempDir()
	if err := os.Chmod(missingDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, reason, err := ReadDaemonDesired(missingDir, now); err != nil || reason != ReasonMissing {
		t.Fatalf("missing reason=%q err=%v", reason, err)
	}
}
