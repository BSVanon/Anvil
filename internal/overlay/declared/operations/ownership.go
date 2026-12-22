package operations

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

var chownDeclarationPath = os.Chown

func dataDirectoryOwner(path string) (uid, gid int, err error) {
	owner, err := os.Stat(path)
	if err != nil {
		return 0, 0, fmt.Errorf("stat data directory: %w", err)
	}
	stat, ok := owner.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("stat data directory owner")
	}
	return int(stat.Uid), int(stat.Gid), nil
}

// writeOwnedDeclaration gives every path the CLI creates the owner of the
// data directory. Existing declaration files retain their current owner via
// AtomicWriteFile's replacement semantics.
func writeOwnedDeclaration(dir, path string, data []byte) error {
	uid, gid, err := dataDirectoryOwner(filepath.Dir(filepath.Clean(dir)))
	if err != nil {
		return err
	}
	_, dirErr := os.Stat(dir)
	createdDir := os.IsNotExist(dirErr)
	if dirErr != nil && !createdDir {
		return fmt.Errorf("stat declarations directory: %w", dirErr)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create declarations directory: %w", err)
	}
	if createdDir {
		if err := os.Chmod(dir, 0o750); err != nil {
			_ = os.Remove(dir)
			return fmt.Errorf("chmod declarations directory: %w", err)
		}
		if err := chownDeclarationPath(dir, uid, gid); err != nil {
			_ = os.Remove(dir)
			return fmt.Errorf("chown declarations directory: %w", err)
		}
	}
	_, fileErr := os.Stat(path)
	createdFile := os.IsNotExist(fileErr)
	if fileErr != nil && !createdFile {
		return fmt.Errorf("stat declaration: %w", fileErr)
	}
	if err := sitesfile.AtomicWriteFile(path, data, 0o640, uid, gid); err != nil {
		return err
	}
	if createdFile {
		if err := chownDeclarationPath(path, uid, gid); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("chown declaration: %w", err)
		}
	}
	return nil
}
