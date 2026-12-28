package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
)

var errPersistenceStep = errors.New("injected persistence failure")

func failStep[S comparable](at S, err error) func(S) error {
	return func(step S) error {
		if step == at {
			return err
		}
		return nil
	}
}

func atomicFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "record")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireOnlyFile(t *testing.T, path, want string) {
	t.Helper()
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil || !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Fatalf("entries = %v, err = %v", names, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("file = %q, err = %v, want %q", got, err, want)
	}
}

func TestAtomicWriteStepFailures(t *testing.T) {
	for _, tc := range []struct {
		step WriteStep
		want Durability
		data string
	}{
		{WriteTempWrite, NotWritten, "old"},
		{WriteFileSync, NotWritten, "old"},
		{WriteRename, NotWritten, "old"},
		{WriteDirSync, Uncertain, "new"},
	} {
		t.Run(string(tc.step), func(t *testing.T) {
			path := atomicFixture(t)
			err := WriteFileAtomic(path, []byte("new"), WriteOptions{
				Perm: 0600, UID: -1, GID: -1, Before: failStep(tc.step, errPersistenceStep),
			})
			if !errors.Is(err, errPersistenceStep) || Classify(err) != tc.want {
				t.Fatalf("write error = %v (%v), want injected error classified %v", err, Classify(err), tc.want)
			}
			requireOnlyFile(t, path, tc.data)
		})
	}
}

func TestPreChangeErrorsWrappingDirSyncSentinel(t *testing.T) {
	injected := fmt.Errorf("another operation: %w", ErrDirSyncUncertain)
	for _, name := range []string{"rename hook", "write check", "remove hook"} {
		t.Run(name, func(t *testing.T) {
			path := atomicFixture(t)
			opts := WriteOptions{Perm: 0600, UID: -1, GID: -1}
			var err error
			switch name {
			case "rename hook":
				opts.Before = failStep(WriteRename, injected)
				err = WriteFileAtomic(path, []byte("new"), opts)
			case "write check":
				opts.Check = func() error { return injected }
				err = WriteFileAtomic(path, []byte("new"), opts)
			case "remove hook":
				err = RemoveDurable(path, failStep(RemoveFile, injected))
			}
			if !errors.Is(err, injected) || Classify(err) != NotWritten {
				t.Errorf("error = %v (%v), want injected error classified NotWritten", err, Classify(err))
			}
			requireOnlyFile(t, path, "old")
		})
	}
}

func TestAtomicWriteReportsFailedStagingCleanup(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires directory write permissions to be enforced")
	}
	path := atomicFixture(t)
	dir := filepath.Dir(path)
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Error(err)
		}
	})
	err := WriteFileAtomic(path, []byte("new"), WriteOptions{
		Perm: 0600, UID: -1, GID: -1,
		Check: func() error {
			if err := os.Chmod(dir, 0500); err != nil {
				t.Fatal(err)
			}
			return errPersistenceStep
		},
	})
	if !errors.Is(err, errPersistenceStep) || Classify(err) != NotWritten {
		t.Errorf("error = %v (%v), want check error classified NotWritten", err, Classify(err))
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || string(got) != "old" {
		t.Errorf("target = %q, err = %v, want old bytes", got, readErr)
	}
	leftovers, globErr := filepath.Glob(path + ".*.tmp")
	if globErr != nil || len(leftovers) != 1 {
		t.Fatalf("staging files = %v, err = %v, want one leftover", leftovers, globErr)
	}
	var pathErr *os.PathError
	if !errors.Is(err, os.ErrPermission) || !errors.As(err, &pathErr) ||
		pathErr.Op != "remove" || pathErr.Path != leftovers[0] {
		t.Errorf("error = %v, want cleanup permission error for %q", err, leftovers[0])
	}
}

func TestAtomicWriteRealDirSyncFailure(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	dir := filepath.Join(parent, "dir")
	path := filepath.Join(dir, "record")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	moved := parent + "-moved"
	err := WriteFileAtomic(path, []byte("new"), WriteOptions{
		Perm: 0600, UID: -1, GID: -1,
		Before: func(step WriteStep) error {
			if step == WriteDirSync {
				// Replace an ancestor with a file so opening the sync directory
				// fails even for a process that can bypass permissions.
				if err := os.Rename(parent, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(parent, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		},
	})
	var pathErr *os.PathError
	if Classify(err) != Uncertain || !errors.Is(err, ErrDirSyncUncertain) ||
		!errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != dir {
		t.Fatalf("write error = %v (%v), want uncertain directory-open failure at %q", err, Classify(err), dir)
	}
	requireOnlyFile(t, filepath.Join(moved, "dir", "record"), "new")
}

func TestDirectoryTargetSyscallFailures(t *testing.T) {
	for _, name := range []string{"rename", "remove"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "record")
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			child := filepath.Join(path, "child")
			if err := os.WriteFile(child, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}

			if name == "rename" {
				err := WriteFileAtomic(path, []byte("new"), WriteOptions{Perm: 0600, UID: -1, GID: -1})
				var linkErr *os.LinkError
				if Classify(err) != NotWritten || !errors.As(err, &linkErr) ||
					linkErr.Op != "rename" || linkErr.New != path {
					t.Errorf("error = %v (%v), want rename syscall error classified NotWritten", err, Classify(err))
				}
			} else {
				err := RemoveDurable(path, nil)
				var pathErr *os.PathError
				if Classify(err) != NotWritten || !errors.As(err, &pathErr) ||
					pathErr.Op != "remove" || pathErr.Path != path {
					t.Errorf("error = %v (%v), want remove syscall error classified NotWritten", err, Classify(err))
				}
			}
			requireOnlyFile(t, child, "old")
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
				t.Fatalf("parent entries = %v, err = %v, want only target directory", entries, err)
			}
		})
	}
}

func TestDurableOperationsSync(t *testing.T) {
	path := atomicFixture(t)
	var synced []string
	original := syncFile
	t.Cleanup(func() { syncFile = original })
	syncFile = func(file *os.File) error {
		info, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			synced = append(synced, "directory")
		} else {
			synced = append(synced, "file")
		}
		return original(file)
	}

	err := WriteFileAtomic(path, []byte("new"), WriteOptions{Perm: 0600, UID: -1, GID: -1})
	if err != nil || !slices.Equal(synced, []string{"file", "directory"}) {
		t.Errorf("write error = %v, syncs = %v, want file then directory", err, synced)
	}
	for _, name := range []string{"present", "absent"} {
		t.Run(name, func(t *testing.T) {
			synced = nil
			if err := RemoveDurable(path, nil); err != nil || !slices.Equal(synced, []string{"directory"}) {
				t.Errorf("remove error = %v, syncs = %v, want directory sync", err, synced)
			}
		})
	}
}

func TestRemoveDurableSteps(t *testing.T) {
	t.Run("before remove", func(t *testing.T) {
		path := atomicFixture(t)
		err := RemoveDurable(path, failStep(RemoveFile, errPersistenceStep))
		if !errors.Is(err, errPersistenceStep) || Classify(err) != NotWritten {
			t.Fatalf("remove error = %v (%v), want injected error classified NotWritten", err, Classify(err))
		}
		requireOnlyFile(t, path, "old")
	})
	t.Run("after remove", func(t *testing.T) {
		path := atomicFixture(t)
		err := RemoveDurable(path, failStep(RemoveDirSync, errPersistenceStep))
		if !errors.Is(err, errPersistenceStep) || Classify(err) != Uncertain {
			t.Fatalf("remove error = %v (%v), want injected error classified Uncertain", err, Classify(err))
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat removed file: %v", err)
		}
	})
	t.Run("already missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing")
		var steps []RemoveStep
		err := RemoveDurable(path, func(step RemoveStep) error {
			steps = append(steps, step)
			return nil
		})
		if err != nil || !slices.Equal(steps, []RemoveStep{RemoveFile, RemoveDirSync}) {
			t.Fatalf("remove error = %v, steps = %v, want remove followed by directory sync", err, steps)
		}
	})
	t.Run("real sync failure after missing file", func(t *testing.T) {
		dir := t.TempDir()
		err := RemoveDurable(filepath.Join(dir, "missing"), func(step RemoveStep) error {
			if step == RemoveDirSync {
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		})
		if !errors.Is(err, os.ErrNotExist) || Classify(err) != Uncertain {
			t.Fatalf("remove error = %v (%v), want uncertain directory-open failure", err, Classify(err))
		}
	})
}

func TestAtomicWriteENOSPC(t *testing.T) {
	for _, step := range []WriteStep{WriteTempWrite, WriteFileSync} {
		t.Run(string(step), func(t *testing.T) {
			path := atomicFixture(t)
			err := WriteFileAtomic(path, []byte("new"), WriteOptions{
				Perm: 0600, UID: -1, GID: -1, Before: failStep(step, syscall.ENOSPC),
			})
			if !errors.Is(err, syscall.ENOSPC) || Classify(err) != NotWritten {
				t.Fatalf("write error = %v (%v), want ENOSPC classified NotWritten", err, Classify(err))
			}
			requireOnlyFile(t, path, "old")
		})
	}
}

func TestUncertainWriteSurvivesReopen(t *testing.T) {
	path := atomicFixture(t)
	err := WriteFileAtomic(path, []byte("new"), WriteOptions{
		Perm: 0600, UID: -1, GID: -1, Before: failStep(WriteDirSync, errPersistenceStep),
	})
	if Classify(err) != Uncertain {
		t.Fatalf("write error = %v (%v), want Uncertain", err, Classify(err))
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("surviving file = %q, err = %v", data, err)
	}
	requireOnlyFile(t, path, "new")
}

func TestAtomicWriteRetryAfterUncertain(t *testing.T) {
	path := atomicFixture(t)
	opts := WriteOptions{Perm: 0600, UID: -1, GID: -1, Before: failStep(WriteDirSync, errPersistenceStep)}
	if err := WriteFileAtomic(path, []byte("first"), opts); Classify(err) != Uncertain {
		t.Fatalf("first write error = %v (%v), want Uncertain", err, Classify(err))
	}
	opts.Before = nil
	if err := WriteFileAtomic(path, []byte("second"), opts); Classify(err) != Committed {
		t.Fatalf("retry error = %v (%v), want Committed", err, Classify(err))
	}
	requireOnlyFile(t, path, "second")
}
