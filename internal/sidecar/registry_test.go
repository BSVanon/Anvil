package sidecar

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const exampleUpstream = "http://127.0.0.1:43210"

type testRegistryLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *testRegistryLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(data)
}

func (l *testRegistryLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

func TestEntryValidationInAddSetAndLoad(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Entry)
	}{
		{"empty name", func(e *Entry) { e.Name = "" }},
		{"bad leading name", func(e *Entry) { e.Name = "-bad" }},
		{"bad name characters", func(e *Entry) { e.Name = "UP_per" }},
		{"long name", func(e *Entry) { e.Name = strings.Repeat("a", 33) }},
		{"hostname", func(e *Entry) { e.Upstream = "http://sidecar.test:1234" }},
		{"localhost", func(e *Entry) { e.Upstream = "http://localhost:1234" }},
		{"wildcard", func(e *Entry) { e.Upstream = "http://0.0.0.0:1234" }},
		{"public IP", func(e *Entry) { e.Upstream = "http://8.8.8.8:1234" }},
		{"different loopback", func(e *Entry) { e.Upstream = "http://127.0.0.2:1234" }},
		{"https", func(e *Entry) { e.Upstream = "https://127.0.0.1:1234" }},
		{"upstream path", func(e *Entry) { e.Upstream += "/" }},
		{"query", func(e *Entry) { e.Upstream += "?q=1" }},
		{"fragment", func(e *Entry) { e.Upstream += "#" }},
		{"userinfo", func(e *Entry) { e.Upstream = "http://user@127.0.0.1:1234" }},
		{"missing port", func(e *Entry) { e.Upstream = "http://[::1]" }},
		{"zero port", func(e *Entry) { e.Upstream = "http://127.0.0.1:0" }},
		{"leading zero port", func(e *Entry) { e.Upstream = "http://127.0.0.1:01" }},
		{"six-digit port", func(e *Entry) { e.Upstream = "http://[::1]:100000" }},
		{"oversized port text", func(e *Entry) { e.Upstream = "http://127.0.0.1:" + strings.Repeat("0", 65536) + "1" }},
		{"large port", func(e *Entry) { e.Upstream = "http://[::1]:65536" }},
		{"nondecimal port", func(e *Entry) { e.Upstream = "http://[::1]:+1" }},
		{"relative base", func(e *Entry) { e.BasePath = "base" }},
		{"base traversal", func(e *Entry) { e.BasePath = "/a..b" }},
		{"base dot segment", func(e *Entry) { e.BasePath = "/./a" }},
		{"encoded base traversal", func(e *Entry) { e.BasePath = "/%2E%2e/a" }},
		{"double-encoded base", func(e *Entry) { e.BasePath = "/%252e%252e/child" }},
		{"base dot parameter", func(e *Entry) { e.BasePath = "/.;/child" }},
		{"base dots and semicolons", func(e *Entry) { e.BasePath = "/.%3b%2e/child" }},
		{"encoded base separator", func(e *Entry) { e.BasePath = "/a%2fb" }},
		{"base backslash", func(e *Entry) { e.BasePath = "/a\\b" }},
		{"long base", func(e *Entry) { e.BasePath = "/" + strings.Repeat("a", 128) }},
		{"relative health", func(e *Entry) { e.HealthPath = "health" }},
		{"health traversal", func(e *Entry) { e.HealthPath = "/../health" }},
		{"double-encoded health", func(e *Entry) { e.HealthPath = "/%252E%252e" }},
		{"health dot parameter", func(e *Entry) { e.HealthPath = "/%2e%2e;x" }},
		{"health dots and semicolons", func(e *Entry) { e.HealthPath = "/.%3b%2e/health" }},
		{"long health", func(e *Entry) { e.HealthPath = "/" + strings.Repeat("a", 128) }},
		{"unsupported method", func(e *Entry) { e.Methods = []string{"HEAD"} }},
		{"duplicate method", func(e *Entry) { e.Methods = []string{"GET", "GET"} }},
		{"auth", func(e *Entry) { e.Auth = "unknown" }},
		{"negative price", func(e *Entry) { e.PriceSats = -1 }},
		{"large price", func(e *Entry) { e.PriceSats = 100000001 }},
		{"zero timeout", func(e *Entry) { e.TimeoutSecs = 0 }},
		{"long timeout", func(e *Entry) { e.TimeoutSecs = 121 }},
		{"zero body", func(e *Entry) { e.MaxBodyBytes = 0 }},
		{"large body", func(e *Entry) { e.MaxBodyBytes = 8388609 }},
		{"zero response", func(e *Entry) { e.MaxResponseBytes = 0 }},
		{"large response", func(e *Entry) { e.MaxResponseBytes = 33554433 }},
		{"zero concurrency", func(e *Entry) { e.MaxConcurrent = 0 }},
		{"large concurrency", func(e *Entry) { e.MaxConcurrent = 513 }},
		{"long description", func(e *Entry) { e.Description = strings.Repeat("é", 141) }},
		{"nonprintable description", func(e *Entry) { e.Description = "line\n" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			entry := DefaultEntry("test", exampleUpstream)
			tc.edit(&entry)
			if r.Add(entry) == nil {
				t.Fatal("invalid entry accepted by Add")
			}
			seed := DefaultEntry(entry.Name, exampleUpstream)
			if !namePattern.MatchString(seed.Name) {
				seed.Name = "test"
			}
			if err := r.Add(seed); err != nil {
				t.Fatal(err)
			}
			if r.Set(entry) == nil {
				t.Fatal("invalid replacement accepted by Set")
			}
			writeTestStateEntries(t, r, entry)
			if err := r.Load(); err == nil || len(r.List()) != 0 {
				t.Fatalf("Load = %v, list = %v", err, r.List())
			}
		})
	}
}

func TestEntryAllowsNormalPathParametersInAddSetAndLoad(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("x", exampleUpstream)
	entry.BasePath, entry.HealthPath = "/base;x", "/health;y"
	if err := r.Add(entry); err != nil {
		t.Fatal(err)
	}
	entry.BasePath, entry.HealthPath = "/base;y", "/health;x"
	if err := r.Set(entry); err != nil {
		t.Fatal(err)
	}
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.Get(entry.Name); !ok || got.BasePath != entry.BasePath || got.HealthPath != entry.HealthPath {
		t.Fatalf("loaded paths = %q and %q", got.BasePath, got.HealthPath)
	}
}

func TestRegistryDefaultsCapacityAndUniqueNames(t *testing.T) {
	r := New(t.TempDir(), nil)
	if err := os.WriteFile(r.path, []byte(`[{"name":"x","upstream":"http://[::1]:65535"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	got, ok := r.Get("x")
	got.revision = ""
	if want := DefaultEntry("x", "http://[::1]:65535"); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	if err := r.Add(got); err == nil {
		t.Fatal("added duplicate name")
	}
	for i := 1; i < maxEntries; i++ {
		if err := r.Add(DefaultEntry(fmt.Sprintf("test-%d", i), exampleUpstream)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Add(DefaultEntry("extra", exampleUpstream)); err == nil {
		t.Fatal("added entry beyond capacity")
	}
	entries := r.List()
	entries[0].Methods[0] = "changed"
	entry, _ := r.Get(entries[0].Name)
	if entry.Methods[0] != "GET" {
		t.Fatal("List aliased registry storage")
	}
	good := testStateBytes(t, r)
	writeTestStateEntries(t, r, append(r.List(), DefaultEntry("extra", exampleUpstream))...)
	if r.Load() == nil || len(r.List()) != 0 {
		t.Fatal("loaded entries beyond capacity")
	}
	writeTestStateBytes(t, r, good)
	writeTestStateEntries(t, r, got, got)
	if r.Load() == nil || len(r.List()) != 0 {
		t.Fatal("loaded duplicate names")
	}
}

func TestRegistryAndSecretsAtomicPrivateWrites(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	entry := DefaultEntry("x", exampleUpstream)
	if err := r.Add(entry); err != nil {
		t.Fatal(err)
	}
	first, ok := r.secrets.Secret("x")
	if raw, err := hex.DecodeString(first); !ok || err != nil || len(raw) != 32 {
		t.Fatal("add did not create a 32-byte secret")
	}
	if got, err := r.secrets.Ensure("x"); err != nil || got != first {
		t.Fatal("ensure did not reuse the existing secret")
	}
	assertReplaced := func(path string, write func() error) {
		t.Helper()
		before, err := os.Stat(path)
		if err != nil || before.Mode().Perm() != 0600 {
			t.Fatalf("initial file mode: %v %v", before, err)
		}
		old, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer old.Close()
		if err := write(); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil || after.Mode().Perm() != 0600 || os.SameFile(before, after) {
			t.Fatalf("file was not privately replaced: %v %v", after, err)
		}
	}
	entry.Advertise = false
	path := statePath(r.path)
	assertReplaced(path, func() error { return r.Set(entry) })
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Get("x"); got.Advertise {
		t.Fatal("explicit false was lost")
	}
	assertReplaced(path, func() error {
		next, err := r.secrets.Rotate("x")
		if next == first || next == "" {
			t.Error("secret did not rotate")
		}
		return err
	})
	if err := r.Remove("x"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.secrets.Secret("x"); ok {
		t.Fatal("removed entry still has a secret")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("secret file mode after remove: %v %v", info, err)
	}
	if err := r.Load(); err != nil || len(r.List()) != 0 {
		t.Fatalf("reload after removing last entry = %v, len = %d", err, len(r.List()))
	}
}

func TestWatcherReloadsAndMalformedLogsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs testRegistryLog
		r := New(t.TempDir(), slog.New(slog.NewTextHandler(&logs, nil)))
		if err := r.Load(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		synctest.Wait()
		if output := logs.String(); output != "" {
			t.Fatalf("missing file logged: %s", output)
		}
		// An empty methods list remains representable after reload.
		entry := DefaultEntry("x", exampleUpstream)
		entry.Methods = []string{}
		writeRegistryTest(t, r.path, []Entry{entry})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got, ok := r.Get("x"); !ok || got.Methods == nil || len(got.Methods) != 0 {
			t.Fatal("watcher did not load changed file within five seconds")
		}
		secret, ok := r.secrets.Secret("x")
		if !ok {
			t.Fatal("watcher did not provision the secret")
		}
		if err := os.WriteFile(statePath(r.path), []byte("malformed "+secret), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		entries := r.List()
		output := logs.String()
		if len(entries) != 0 || strings.Count(output, StateDamaged) != 1 ||
			strings.Contains(output, secret) || strings.Contains(output, "malformed "+secret) {
			t.Fatalf("unexpected malformed-file handling (registry size %d)", len(entries))
		}
		if err := os.Remove(statePath(r.path)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, ok := r.secrets.Secret("x"); ok {
			t.Fatal("deleting the registry did not remove its secret")
		}
	})
}

func TestMalformedSecretIsNotReportedInErrorsOrLogs(t *testing.T) {
	var logs bytes.Buffer
	r := New(t.TempDir(), slog.New(slog.NewTextHandler(&logs, nil)))
	if err := r.Add(DefaultEntry("x", exampleUpstream)); err != nil {
		t.Fatal(err)
	}
	secret, _ := r.secrets.Secret("x")
	if err := os.WriteFile(statePath(r.path), []byte(`{"x":"`+secret+`","oops":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.secrets.Rotate("x"); !errors.Is(err, errSecrets) {
		t.Fatal("expected a fixed secrets error")
	}
	if err := r.Load(); !errors.Is(err, stateError(StateDamaged)) || len(r.List()) != 0 {
		t.Fatal("expected load to fail closed")
	}
	if strings.Contains(logs.String(), secret) || !strings.Contains(logs.String(), StateDamaged) {
		t.Fatal("invalid secrets file was not reported by code alone")
	}
}

func writeRegistryTest(t *testing.T, path string, entries []Entry) {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Clean(path), data, 0600); err != nil {
		t.Fatal(err)
	}
}
