package sidecar

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCorruptOrUnreadableSecretBlocksAddAndSet(t *testing.T) {
	for _, tc := range []struct {
		name, contents string
		mode           os.FileMode
	}{
		{"corrupt", "{", 0600},
		{"wrong mode", "{}", 0644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			x := DefaultEntry("x", exampleUpstream)
			if err := r.Add(x); err != nil {
				t.Fatal(err)
			}
			before := r.List()
			registry, err := os.ReadFile(r.path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(r.secrets.path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(r.secrets.path, []byte(tc.contents), tc.mode); err != nil {
				t.Fatal(err)
			}
			x.Description = "replacement"
			for _, mutate := range []func() error{
				func() error { return r.Add(DefaultEntry("y", exampleUpstream)) },
				func() error { return r.Set(x) },
			} {
				if err := mutate(); !errors.Is(err, errSecrets) {
					t.Fatalf("mutation error = %v, want secrets error", err)
				}
				got, err := os.ReadFile(r.path)
				if err != nil || !bytes.Equal(got, registry) || !reflect.DeepEqual(before, r.List()) {
					t.Fatalf("failed mutation changed registry: %v %v", err, r.List())
				}
			}
		})
	}
}

func TestPostCommitSecretFailureKeepsSnapshotAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		r := New(t.TempDir(), slog.New(slog.NewTextHandler(&logs, nil)))
		for _, name := range []string{"x", "y"} {
			if err := r.Add(DefaultEntry(name, exampleUpstream)); err != nil {
				t.Fatal(err)
			}
		}
		valid, err := os.ReadFile(r.secrets.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.secrets.path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := r.Remove("x"); !errors.Is(err, ErrRepairPending) {
			t.Fatalf("committed removal reported failure: %v", err)
		}
		check := func() {
			t.Helper()
			if entries := r.List(); len(entries) != 1 || entries[0].Name != "y" {
				t.Fatalf("committed snapshot lost after failed reconciliation: %v", entries)
			}
			if count := strings.Count(logs.String(), secretsWarning); count != 1 {
				t.Fatalf("secrets warnings = %d, want 1", count)
			}
		}
		check()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		synctest.Wait()
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()
		check()
		if err := os.WriteFile(r.secrets.path, valid, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if _, ok := r.secrets.Secret("x"); ok {
			t.Fatal("watcher did not remove the obsolete secret on the next tick")
		}
		if _, ok := r.secrets.Secret("y"); !ok {
			t.Fatal("watcher lost the retained secret")
		}
		check()
	})
}

func TestSecretFileSymlinkRefused(t *testing.T) {
	r := New(t.TempDir(), nil)
	if err := r.Add(DefaultEntry("x", exampleUpstream)); err != nil {
		t.Fatal(err)
	}
	target := r.secrets.path + ".target"
	if err := os.Rename(r.secrets.path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, r.secrets.path); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.secrets.Secret("x"); ok {
		t.Fatal("read secret through a symlink")
	}
	if _, err := r.secrets.Rotate("x"); !errors.Is(err, errSecrets) {
		t.Fatalf("Rotate with symlink: %v", err)
	}
	if err := r.Load(); !errors.Is(err, errSecrets) {
		t.Fatalf("Load with symlink: %v", err)
	}
}

func TestRegistryFileSizeBounds(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("x", "http://127.0.0.1:1")
	if err := r.Add(entry); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(r.path, strings.Repeat("a", maxSidecarFileBytes-3)); err != nil {
		t.Fatalf("exact-size write: %v", err)
	}
	if err := writeJSON(r.path, strings.Repeat("a", maxSidecarFileBytes-2)); err == nil {
		t.Fatal("write accepted more than 64 KiB")
	}
	info, err := os.Stat(r.path)
	if err != nil || info.Size() != maxSidecarFileBytes {
		t.Fatalf("over-limit write changed the file: %v %v", info, err)
	}
	// A semantically valid registry padded past the read bound cannot be
	// loaded or used as the basis of either mutation.
	writeRegistryTest(t, r.path, []Entry{entry})
	raw, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, bytes.Repeat([]byte{' '}, maxSidecarFileBytes-len(raw)+1)...)
	if err := os.WriteFile(r.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if r.Add(DefaultEntry("y", exampleUpstream)) == nil || r.Set(entry) == nil || r.Load() == nil {
		t.Fatal("accepted an oversized registry")
	}
	got, err := os.ReadFile(r.path)
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("failed mutation wrote the oversized registry")
	}
}

func TestWatcherDetectsSameSizeAndMtimeEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(t.TempDir(), nil)
		entry := DefaultEntry("x", exampleUpstream)
		entry.Description = "first"
		if err := r.Add(entry); err != nil {
			t.Fatal(err)
		}
		entry, _ = r.Get("x")
		before, err := os.Stat(r.path)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		synctest.Wait()
		for _, tc := range []struct {
			description string
			replace     bool
		}{{"other", true}, {"third", false}} {
			entry.Description = tc.description
			path := r.path
			if tc.replace {
				path += ".replacement"
				if err := writeEntries(path, []Entry{entry}); err != nil {
					t.Fatal(err)
				}
			} else {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, bytes.Replace(raw, []byte("other"), []byte("third"), 1), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			if tc.replace {
				if err := os.Rename(path, r.path); err != nil {
					t.Fatal(err)
				}
			}
			after, err := os.Stat(r.path)
			if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
				t.Fatalf("fixture did not preserve metadata: %v %v", after, err)
			}
			time.Sleep(time.Second + time.Millisecond)
			synctest.Wait()
			if got, _ := r.Get("x"); got.Description != tc.description {
				t.Fatalf("next watcher tick loaded %q, want %q", got.Description, tc.description)
			}
			before = after
		}
	})
}

func TestWatcherLockWaitKeepsSnapshotAccessibleAndCanCancel(t *testing.T) {
	for _, name := range []string{"registry", "secrets"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(t.TempDir(), nil)
				entry := DefaultEntry("x", exampleUpstream)
				if err := r.Add(entry); err != nil {
					t.Fatal(err)
				}
				lockPath := r.path
				if name == "secrets" {
					lockPath = r.secrets.path
				}
				err := withSidecarLock(t.Context(), lockPath, true, func(bool) error {
					other := DefaultEntry("y", exampleUpstream)
					writeRegistryTest(t, r.path, []Entry{entry, other})
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan struct{})
					go func() {
						defer close(done)
						r.Run(ctx)
					}()
					synctest.Wait()
					time.Sleep(time.Second + time.Millisecond)
					synctest.Wait()
					if len(r.disk) != 1 {
						t.Fatal("watcher did not encounter the held lock")
					}
					if got, ok := r.Get("x"); !ok || got.Name != "x" {
						t.Fatal("serving snapshot was unavailable during lock wait")
					}
					cancel()
					<-done
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestLoadMissingRegistryDoesNotWaitForHeldLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(t.TempDir(), nil)
		err := withSidecarLock(t.Context(), r.path, true, func(bool) error {
			loaded := make(chan error, 1)
			go func() { loaded <- r.Load() }()
			synctest.Wait()
			select {
			case err := <-loaded:
				return err
			default:
				t.Fatal("startup waited for the lock with no registry file")
				return nil
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestReloadWithUnusableRegistryLockFailsClosed(t *testing.T) {
	for _, name := range []string{"symlink", "directory"} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			dir := t.TempDir()
			if err := New(dir, nil).Add(DefaultEntry("x", exampleUpstream)); err != nil {
				t.Fatal(err)
			}
			r := New(dir, slog.New(slog.NewTextHandler(&logs, nil)))
			if err := r.Load(); err != nil {
				t.Fatal(err)
			}
			entry, ok := r.Get("x")
			if !ok {
				t.Fatal("initial load did not publish x")
			}
			r.services[entry.Name].status.Healthy = true
			lock := r.path + ".lock"
			if err := os.Rename(lock, lock+".old"); err != nil {
				t.Fatal(err)
			}
			if name == "symlink" {
				if err := os.Symlink(lock+".old", lock); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(r.path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(lock, 0700); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := r.load(t.Context(), false); !errors.Is(err, errRegistry) {
					t.Fatalf("reload with unusable lock = %v, want registry error", err)
				}
			}
			if len(r.List()) != 0 {
				t.Fatal("reload left entries visible")
			}
			failure := r.Forward(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/svc/x", nil), entry, Caller{})
			if failure == nil || failure.Status != http.StatusServiceUnavailable {
				t.Fatalf("forward with retired entry = %v, want unavailable", failure)
			}
			if strings.Count(logs.String(), "level=WARN") != 1 || strings.Count(logs.String(), "code="+registryWarning) != 1 {
				t.Fatalf("expected one coded warning, got %q", logs.String())
			}
		})
	}
}
