package sidecar

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/stretchr/testify/require"
)

func TestUnifiedStateWriteFailureIsAtomic(t *testing.T) {
	for _, step := range []sitesfile.AtomicWriteStep{
		sitesfile.AtomicWriteTempWrite, sitesfile.AtomicWriteFileSync,
		sitesfile.AtomicWriteRename, sitesfile.AtomicWriteDirSync,
	} {
		t.Run(string(step), func(t *testing.T) {
			dir := t.TempDir()
			r := stateFixtureRegistry(dir)
			a := DefaultEntry("a", "http://127.0.0.1:1")
			a.AdmissionTopics = []string{"tm_new"}
			require.NoError(t, r.Add(a))
			require.NoError(t, r.Add(DefaultEntry("b", "http://127.0.0.1:2")))
			old, err := os.ReadFile(filepath.Join(dir, unifiedFile))
			require.NoError(t, err)
			var steps []sitesfile.AtomicWriteStep
			r.writeRegistry = stateWriter(statePath(r.path), func(current sitesfile.AtomicWriteStep) error {
				steps = append(steps, current)
				if current == step {
					return errors.New("injected write failure")
				}
				return nil
			})
			require.Error(t, r.Remove("a"))
			require.Equal(t, step, steps[len(steps)-1])
			// A second failed mutation cannot broaden the outage to worker B.
			require.Error(t, r.Add(DefaultEntry("c", "http://127.0.0.1:3")))
			next := stateFixtureRegistry(dir)
			require.NoError(t, next.Load())
			state, _, err := readState(statePath(next.path))
			require.NoError(t, err)
			original, err := decodeState(old)
			require.NoError(t, err)
			require.True(t, original.Keys["b"] == state.Keys["b"])
			b, ok := next.Get("b")
			require.True(t, ok)
			next.services["b"].status.Healthy = true
			res, failure := next.Reserve(httptest.NewRequest(http.MethodGet, "/svc/b/", nil), b)
			require.Nil(t, failure)
			res.Release()
			if step == sitesfile.AtomicWriteDirSync {
				require.Len(t, state.Keys, 2)
				require.NotEmpty(t, state.Keys["c"].Key)
				require.NotContains(t, state.Keys, "a")
				require.False(t, next.HasAdmissionBinding("tm_new"))
			} else {
				unchanged, err := os.ReadFile(statePath(next.path))
				require.NoError(t, err)
				require.Equal(t, old, unchanged)
				require.True(t, next.HasAdmissionBinding("tm_new"))
				require.True(t, original.Keys["a"] == state.Keys["a"])
				a, ok := next.Get("a")
				require.True(t, ok)
				next.services["a"].status.Healthy = true
				res, failure := next.Reserve(httptest.NewRequest(http.MethodGet, "/svc/a/", nil), a)
				require.Nil(t, failure)
				res.Release()
			}
		})
	}
}

func TestUnifiedStateResumesInterruptedMigration(t *testing.T) {
	for _, step := range []sitesfile.AtomicWriteStep{
		sitesfile.AtomicWriteTempWrite, sitesfile.AtomicWriteFileSync,
		sitesfile.AtomicWriteRename, sitesfile.AtomicWriteDirSync,
	} {
		t.Run(string(step), func(t *testing.T) {
			dir := t.TempDir()
			files := legacyStateFixture(t, dir)
			r := stateFixtureRegistry(dir)
			r.writeRegistry = stateWriter(statePath(r.path), func(current sitesfile.AtomicWriteStep) error {
				if current == step {
					return errors.New("interrupted migration")
				}
				return nil
			})
			require.Error(t, r.Load())
			for name := range files {
				require.FileExists(t, filepath.Join(dir, name))
			}
			if step == sitesfile.AtomicWriteDirSync {
				// Simulate interruption after the first archival move.
				state, _, err := readState(statePath(r.path))
				require.NoError(t, err)
				staging := filepath.Join(dir, state.Backup+".pending")
				require.DirExists(t, staging)
				require.NoError(t, os.Rename(filepath.Join(dir, legacyRegistryName), filepath.Join(staging, legacyRegistryName)))
			}
			next := stateFixtureRegistry(dir)
			require.NoError(t, next.Load())
			backups, err := filepath.Glob(filepath.Join(dir, v3101ArchivePattern))
			require.NoError(t, err)
			require.Len(t, backups, 1)
			for name, original := range files {
				got, err := os.ReadFile(filepath.Join(backups[0], name))
				require.NoError(t, err)
				require.Equal(t, original, string(got))
			}
			require.True(t, next.HasAdmissionBinding("tm_new"))
			require.Len(t, next.List(), 2)
		})
	}
}

func TestUnifiedStateWriteRejectsReplacedLock(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	entry := DefaultEntry("a", "http://127.0.0.1:1")
	require.NoError(t, r.Add(entry))
	path := statePath(r.path)
	old, err := os.ReadFile(path)
	require.NoError(t, err)
	r.writeRegistry = stateWriter(path, func(step sitesfile.AtomicWriteStep) error {
		if step != sitesfile.AtomicWriteRename {
			return nil
		}
		lock := r.path + ".lock"
		if err := os.Rename(lock, lock+".held"); err != nil {
			return err
		}
		return os.Symlink(lock+".held", lock)
	})
	require.Error(t, r.Remove("a"))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, got)
	require.NoError(t, os.Remove(r.path+".lock"))
	require.NoError(t, os.Rename(r.path+".lock.held", r.path+".lock"))
	next := New(dir, nil)
	require.NoError(t, next.Load())
	require.Len(t, next.List(), 1)
}

func TestUnifiedStateWriteRejectsSameMetadataEdit(t *testing.T) {
	for _, step := range []sitesfile.AtomicWriteStep{sitesfile.AtomicWriteRename, sitesfile.AtomicWriteDirSync} {
		t.Run(string(step), func(t *testing.T) {
			r := New(t.TempDir(), nil)
			entry := DefaultEntry("worker", exampleUpstream)
			require.NoError(t, r.Add(entry))
			path := statePath(r.path)
			var edited []byte
			r.writeRegistry = stateWriter(path, func(current sitesfile.AtomicWriteStep) error {
				if current != step {
					return nil
				}
				before, err := os.Stat(path)
				require.NoError(t, err)
				original := testStateBytes(t, r)
				// Trailing whitespace is outside the payload, so the edited state
				// still decodes. Only a digest of the complete file catches it.
				require.Equal(t, byte('\n'), original[len(original)-1])
				edited = append(original[:len(original)-1], ' ')
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				require.NoError(t, err)
				_, err = f.WriteAt([]byte{' '}, before.Size()-1)
				closeErr := f.Close()
				require.NoError(t, err)
				require.NoError(t, closeErr)
				require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
				after, err := os.Stat(path)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
				require.Equal(t, before.Size(), after.Size())
				require.Equal(t, before.ModTime(), after.ModTime())
				return nil
			})
			entry.Description = "proposed edit"
			require.ErrorIs(t, r.Set(entry), ErrRegistryConflict)
			require.Equal(t, edited, testStateBytes(t, r))
		})
	}
}
