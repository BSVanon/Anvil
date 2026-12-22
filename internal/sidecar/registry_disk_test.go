package sidecar

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/stretchr/testify/require"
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
			good := testStateBytes(t, r)
			path := statePath(r.path)
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0600))
			require.NoError(t, os.Chmod(path, tc.mode))
			want := StateDamaged
			if tc.mode != 0600 {
				want = StateUnreadable
			}
			x.Description = "replacement"
			for _, mutate := range []func() error{
				func() error { return r.Add(DefaultEntry("y", exampleUpstream)) },
				func() error { return r.Set(x) },
			} {
				require.ErrorIs(t, mutate(), stateError(want))
				require.Equal(t, []byte(tc.contents), testStateBytes(t, r))
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, tc.mode, info.Mode())
			}
			writeTestStateBytes(t, r, good)
			require.NoError(t, r.Load())
			require.Equal(t, before, r.List())

		})
	}
}

func TestPostCommitSecretFailureKeepsSnapshotAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs testRegistryLog
		r := New(t.TempDir(), slog.New(slog.NewTextHandler(&logs, nil)))
		for _, name := range []string{"x", "y"} {
			if err := r.Add(DefaultEntry(name, exampleUpstream)); err != nil {
				t.Fatal(err)
			}
		}
		path := statePath(r.path)
		write := r.writeRegistry
		r.writeRegistry = func(data []byte, check func() error) (os.FileInfo, error) {
			staged, err := write(data, check)
			if err != nil {
				return staged, err
			}
			require.NoError(t, os.Chmod(path, 0644))
			return staged, sitesfile.ErrAtomicWriteDirSync
		}
		if err := r.Remove("x"); !errors.Is(err, ErrRepairPending) {
			t.Fatalf("committed removal reported failure: %v", err)
		}
		check := func() {
			t.Helper()
			if entries := r.List(); len(entries) != 1 || entries[0].Name != "y" {
				t.Fatalf("committed snapshot lost after failed reconciliation: %v", entries)
			}
			if count := strings.Count(logs.String(), StateUnreadable); count != 1 {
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
		if err := os.Chmod(path, 0600); err != nil {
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
	path := statePath(r.path)
	target := path + ".target"
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.secrets.Secret("x"); ok {
		t.Fatal("read secret through a symlink")
	}
	if _, err := r.secrets.Rotate("x"); !errors.Is(err, errSecrets) {
		t.Fatalf("Rotate with symlink: %v", err)
	}
	if err := r.Load(); !errors.Is(err, stateError(StateUnreadable)) {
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
	path := statePath(r.path)
	raw := testStateBytes(t, r)
	exact := append(raw, bytes.Repeat([]byte{' '}, maxStateFileBytes-len(raw))...)
	writeTestStateBytes(t, r, exact)
	require.NoError(t, r.Load())
	raw = append(exact, ' ')
	writeTestStateBytes(t, r, raw)
	if r.Add(DefaultEntry("y", exampleUpstream)) == nil || r.Set(entry) == nil || r.Load() == nil {
		t.Fatal("accepted an oversized state snapshot")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("failed mutation wrote the oversized state snapshot")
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
		padTestState(t, r)
		require.NoError(t, r.Load())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		synctest.Wait()
		for _, tc := range []struct {
			description string
			replace     bool
		}{{"other", true}, {"third", false}} {
			editTestStateSameMetadata(t, r, tc.replace, func(state *stateFile) {
				state.Entries[0].Description = tc.description
			})
			time.Sleep(time.Second + time.Millisecond)
			synctest.Wait()
			if got, _ := r.Get("x"); got.Description != tc.description {
				t.Fatalf("next watcher tick loaded %q, want %q", got.Description, tc.description)
			}
		}
	})
}

func TestWatcherLockWaitKeepsSnapshotAccessibleAndCanCancel(t *testing.T) {
	for _, name := range []string{"watcher", "explicit reload"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(t.TempDir(), nil)
				entry := DefaultEntry("x", exampleUpstream)
				if err := r.Add(entry); err != nil {
					t.Fatal(err)
				}
				other := DefaultEntry("y", exampleUpstream)
				current, ok := r.Get("x")
				require.True(t, ok)
				writeTestStateEntries(t, r, current, other)
				err := withSidecarLock(t.Context(), r.path, true, func(bool) error {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan struct{})
					go func() {
						defer close(done)
						if name == "watcher" {
							r.Run(ctx)
						} else {
							_ = r.load(ctx, true)
						}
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
				if err := os.WriteFile(statePath(r.path), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(lock, 0700); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := r.load(t.Context(), false); !errors.Is(err, stateError(StateLock)) {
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
			if strings.Count(logs.String(), "level=WARN") != 1 || strings.Count(logs.String(), "code="+StateLock) != 1 {
				t.Fatalf("expected one coded warning, got %q", logs.String())
			}
		})
	}
}
