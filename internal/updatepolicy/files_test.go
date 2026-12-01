package updatepolicy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadDesiredRejectsMalformedFilesWithoutEcho(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const sentinel = "DO_NOT_ECHO_DESIRED_BYTES"
	valid := `{"enabled":true,"delay_seconds":86400,"generation":1,"updated_at":1796040000}`
	tests := []struct {
		name   string
		reason string
		setup  func(*testing.T, string) int
	}{
		{"bad JSON", ReasonInvalid, writeDesiredFixture(`{"enabled":` + sentinel)},
		{"unknown field", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"delay_seconds":1,"generation":1,"updated_at":1796040000,"sentinel":"` + sentinel + `"}`)},
		{"duplicate field", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"enabled":false,"delay_seconds":1,"generation":1,"updated_at":1796040000}` + sentinel)},
		{"trailing data", ReasonInvalid, writeDesiredFixture(valid + sentinel)},
		{"oversized", ReasonUnsafe, writeDesiredFixture(strings.Repeat(sentinel, MaxDesiredSize))},
		{"delay too large", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"delay_seconds":2592001,"generation":1,"updated_at":1796040000}` + sentinel)},
		{"negative delay", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"delay_seconds":-1,"generation":1,"updated_at":1796040000}` + sentinel)},
		{"future updated_at", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"delay_seconds":1,"generation":1,"updated_at":1796040301}` + sentinel)},
		{"generation above exact JSON range", ReasonInvalid, writeDesiredFixture(`{"enabled":true,"delay_seconds":1,"generation":9007199254740993,"updated_at":1796040000}` + sentinel)},
		{"symlink", ReasonUnsafe, func(t *testing.T, path string) int {
			target := filepath.Join(filepath.Dir(path), "target")
			mustWriteMode(t, target, []byte(sentinel), 0600)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return os.Geteuid()
		}},
		{"hard link", ReasonUnsafe, func(t *testing.T, path string) int {
			mustWriteMode(t, path, []byte(valid+sentinel), 0600)
			if err := os.Link(path, path+".second"); err != nil {
				t.Fatal(err)
			}
			return os.Geteuid()
		}},
		{"wrong owner", ReasonUnsafe, func(t *testing.T, path string) int {
			mustWriteMode(t, path, []byte(valid+sentinel), 0600)
			return os.Geteuid() + 1
		}},
		{"group writable", ReasonUnsafe, func(t *testing.T, path string) int {
			mustWriteMode(t, path, []byte(valid+sentinel), 0620)
			return os.Geteuid()
		}},
		{"directory", ReasonUnsafe, func(t *testing.T, path string) int {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			return os.Geteuid()
		}},
		{"FIFO", ReasonUnsafe, func(t *testing.T, path string) int {
			makeTestFIFO(t, path)
			return os.Geteuid()
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, DesiredFileName)
			owner := test.setup(t, path)
			scope := RootScope{Path: dir, UID: os.Geteuid()}
			_, reason, err := scope.ReadDesired(dir, owner, now)
			if reason != test.reason {
				t.Fatalf("reason=%q want=%q err=%v", reason, test.reason, err)
			}
			observed, marshalErr := json.Marshal(Observed{PerService: map[string]string{"anvil-a": reason}, Outcome: reason, RunningVersion: "test"})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			combined := string(observed)
			if err != nil {
				combined += err.Error()
			}
			if strings.Contains(combined, sentinel) {
				t.Fatalf("refused bytes echoed: %q", combined)
			}
		})
	}
}

func TestDesiredAtomicRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: dir, UID: os.Geteuid()}
	now := time.Now().UTC().Truncate(time.Second)
	want := Desired{Enabled: true, DelaySeconds: 172800, Generation: 7, UpdatedAt: now.Unix()}
	if err := scope.WriteDesired(dir, want, os.Geteuid(), os.Getegid(), now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, DesiredFileName)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("mode=%v err=%v", info.Mode().Perm(), err)
	}
	got, reason, err := scope.ReadDesired(dir, os.Geteuid(), now)
	if err != nil || reason != ReasonValid || got != want {
		t.Fatalf("got=%+v reason=%s err=%v", got, reason, err)
	}
}

func TestUpdateDesiredSerializesWritersOnDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: dir, UID: os.Geteuid()}
	now := time.Now().UTC().Truncate(time.Second)
	const writers = 12
	var wg sync.WaitGroup
	errorsSeen := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(enabled bool) {
			defer wg.Done()
			_, err := UpdateDesired(dir, &enabled, nil, now)
			errorsSeen <- err
		}(i%2 == 0)
	}
	wg.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, reason, err := scope.ReadDesired(dir, os.Geteuid(), now)
	if err != nil || reason != ReasonValid || got.Generation != writers {
		t.Fatalf("desired=%+v reason=%s err=%v", got, reason, err)
	}
}

func TestDaemonUpdateReplacesRootModeDesiredFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	scope := RootScope{Path: dir, UID: os.Geteuid()}
	initial := Desired{DelaySeconds: 1, Generation: 4, UpdatedAt: now.Unix()}
	if err := scope.WriteDesired(dir, initial, os.Geteuid(), os.Getegid(), now); err != nil {
		t.Fatal(err)
	}
	enabled := true
	updated, err := UpdateDesired(dir, &enabled, nil, now.Add(time.Second))
	if err != nil || !updated.Enabled || updated.Generation != 5 {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	info, err := os.Stat(filepath.Join(dir, DesiredFileName))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%v err=%v", info.Mode().Perm(), err)
	}
}

func writeDesiredFixture(body string) func(*testing.T, string) int {
	return func(t *testing.T, path string) int {
		mustWriteMode(t, path, []byte(body), 0600)
		return os.Geteuid()
	}
}

func mustWriteMode(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
