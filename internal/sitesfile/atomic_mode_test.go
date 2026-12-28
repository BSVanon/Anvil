package sitesfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

var statOwner = fsutil.StatOwner

func TestAtomicWriteFile_ModeAppliedBeforeRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	var stagedMode os.FileMode
	var observedBeforeRename bool
	err := AtomicWriteFileWithSteps(path, []byte("new"), 0640, -1, -1, nil,
		func(step AtomicWriteStep) error {
			if step == AtomicWriteRename {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 || stagedMode != 0640 {
					t.Fatalf("before rename: target mode = %o, staged mode = %o", info.Mode().Perm(), stagedMode)
				}
				observedBeforeRename = true
			}
			return nil
		},
		func(info os.FileInfo) { stagedMode = info.Mode().Perm() },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !observedBeforeRename {
		t.Fatal("before-rename modes were not observed")
	}
	if stagedMode != 0640 {
		t.Fatalf("staged mode = %o, want 0640", stagedMode)
	}
}
