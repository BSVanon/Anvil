//go:build linux || darwin

package updatepolicy

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var (
	errAnchorMissing = errors.New("anchored path is missing")
	errAnchorUnsafe  = errors.New("anchored path is unsafe")
)

func openScopedDir(scope RootScope, target string, leafUID int, createLeaf bool) (*os.File, error) {
	root := filepath.Clean(scope.Path)
	target = filepath.Clean(target)
	if !filepath.IsAbs(root) || !filepath.IsAbs(target) {
		return nil, errAnchorUnsafe
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errAnchorUnsafe
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errAnchorUnsafe
	}
	current := os.NewFile(uintptr(fd), root)
	if !safeDirectory(current, scope.UID) {
		current.Close()
		return nil, errAnchorUnsafe
	}
	if rel == "." {
		if leafUID != scope.UID {
			current.Close()
			return nil, errAnchorUnsafe
		}
		return current, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for index, part := range parts {
		last := index == len(parts)-1
		nextFD, openErr := unix.Openat(int(current.Fd()), part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		created := false
		if openErr != nil && last && createLeaf && errors.Is(openErr, unix.ENOENT) {
			mkdirErr := unix.Mkdirat(int(current.Fd()), part, 0755)
			if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				current.Close()
				return nil, errAnchorUnsafe
			}
			created = mkdirErr == nil
			nextFD, openErr = unix.Openat(int(current.Fd()), part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if openErr != nil {
			current.Close()
			if errors.Is(openErr, unix.ENOENT) {
				return nil, errAnchorMissing
			}
			return nil, errAnchorUnsafe
		}
		next := os.NewFile(uintptr(nextFD), part)
		expectedUID := scope.UID
		if last {
			expectedUID = leafUID
		}
		if created {
			_ = unix.Fchmod(nextFD, 0755)
		}
		if !safeDirectory(next, expectedUID) {
			next.Close()
			current.Close()
			return nil, errAnchorUnsafe
		}
		current.Close()
		current = next
	}
	return current, nil
}

func safeDirectory(dir *os.File, ownerUID int) bool {
	var stat unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &stat) != nil {
		return false
	}
	return stat.Mode&unix.S_IFMT == unix.S_IFDIR && int(stat.Uid) == ownerUID && stat.Mode&0022 == 0
}

func openDaemonDataDir(path string, ownerUID int) (*os.File, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || path == string(filepath.Separator) {
		return nil, errAnchorUnsafe
	}
	fd, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errAnchorUnsafe
	}
	current := os.NewFile(uintptr(fd), string(filepath.Separator))
	parts := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
	for _, part := range parts {
		nextFD, openErr := unix.Openat(int(current.Fd()), part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			current.Close()
			return nil, errAnchorUnsafe
		}
		next := os.NewFile(uintptr(nextFD), part)
		current.Close()
		current = next
	}
	if !safeDirectory(current, ownerUID) {
		current.Close()
		return nil, errAnchorUnsafe
	}
	return current, nil
}

func readDesiredAt(dir *os.File, ownerUID, rootUID int, now time.Time) (Desired, string, error) {
	fd, err := unix.Openat(int(dir.Fd()), DesiredFileName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return Desired{}, ReasonMissing, nil
		}
		return Desired{}, ReasonUnsafe, errors.New("desired state could not be opened safely")
	}
	file := os.NewFile(uintptr(fd), DesiredFileName)
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil {
		return Desired{}, ReasonUnsafe, errors.New("desired state metadata is unsafe")
	}
	mode := os.FileMode(stat.Mode).Perm()
	daemonOwned := int(stat.Uid) == ownerUID && mode&0022 == 0
	rootOwned := int(stat.Uid) == rootUID && mode == 0644
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || (!daemonOwned && !rootOwned) || stat.Size > MaxDesiredSize {
		return Desired{}, ReasonUnsafe, errors.New("desired state metadata is unsafe")
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxDesiredSize+1))
	if err != nil || len(raw) > MaxDesiredSize {
		return Desired{}, ReasonUnsafe, errors.New("desired state could not be read safely")
	}
	desired, err := ParseDesired(raw, now)
	if err != nil {
		return Desired{}, ReasonInvalid, err
	}
	return desired, ReasonValid, nil
}

func openRootFileParent(scope RootScope, path string, create bool) (*os.File, string, error) {
	if !filepath.IsAbs(path) || filepath.Base(path) == "." || filepath.Base(path) == string(filepath.Separator) {
		return nil, "", errAnchorUnsafe
	}
	dir, err := openScopedDir(scope, filepath.Dir(path), scope.UID, create)
	if err != nil {
		return nil, "", err
	}
	return dir, filepath.Base(path), nil
}

func readRootFile(scope RootScope, path string, limit int64) ([]byte, error) {
	return readRootFileWithStat(scope, path, limit, nil)
}

func readRootFileWithStat(scope RootScope, path string, limit int64, identity *unix.Stat_t) ([]byte, error) {
	dir, name, err := openRootFileParent(scope, path, false)
	if errors.Is(err, errAnchorMissing) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, errAnchorUnsafe
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || int(stat.Uid) != scope.UID || stat.Mode&0022 != 0 || stat.Size > limit {
		return nil, errAnchorUnsafe
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errAnchorUnsafe
	}
	if identity != nil {
		*identity = stat
	}
	return raw, nil
}

var (
	atomicBeforeRenameHook    func(*os.File, string)
	atomicAfterRenameSyncHook func(*os.File, string)
)

func atomicWriteAt(dir *os.File, name, prefix string, raw []byte, mode os.FileMode, uid, gid int) error {
	return atomicWriteAtWithStat(dir, name, prefix, raw, mode, uid, gid, nil)
}

func atomicWriteAtWithStat(dir *os.File, name, prefix string, raw []byte, mode os.FileMode, uid, gid int, identity *unix.Stat_t) (err error) {
	tmpName, fd, err := createTempAt(dir, prefix)
	if err != nil {
		return err
	}
	tmp := os.NewFile(uintptr(fd), tmpName)
	var created unix.Stat_t
	if err := unix.Fstat(fd, &created); err != nil {
		_ = tmp.Close()
		return err
	}
	var written unix.Stat_t
	renamed := false
	defer func() {
		_ = tmp.Close()
		unlinkEntryIfSame(dir, tmpName, uint64(created.Dev), uint64(created.Ino))
		if err != nil && renamed {
			unlinkEntryIfSame(dir, name, uint64(written.Dev), uint64(written.Ino))
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if uid >= 0 || gid >= 0 {
		if err := unix.Fchown(fd, uid, gid); err != nil {
			return err
		}
	}
	if err := unix.Fchmod(fd, uint32(mode.Perm())); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if atomicBeforeRenameHook != nil {
		atomicBeforeRenameHook(dir, tmpName)
	}
	expectedUID := uid
	if expectedUID < 0 {
		expectedUID = os.Geteuid()
	}
	if !tempEntryReady(dir, tmpName, fd, expectedUID, mode, &written) {
		return errors.New("temporary file entry changed during write")
	}
	if err := unix.Renameat(int(dir.Fd()), tmpName, int(dir.Fd()), name); err != nil {
		return err
	}
	renamed = true
	if err := unix.Fsync(int(dir.Fd())); err != nil {
		return err
	}
	if atomicAfterRenameSyncHook != nil {
		atomicAfterRenameSyncHook(dir, name)
	}
	if !finalEntryMatches(dir, name, &written) {
		return errors.New("final file changed during write")
	}
	if identity != nil {
		*identity = written
	}
	return nil
}

func tempEntryReady(dir *os.File, name string, fd, expectedUID int, mode os.FileMode, result *unix.Stat_t) bool {
	var opened, named unix.Stat_t
	if unix.Fstat(fd, &opened) != nil || unix.Fstatat(int(dir.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	if opened.Dev != named.Dev || opened.Ino != named.Ino || opened.Mode&unix.S_IFMT != unix.S_IFREG || opened.Nlink != 1 ||
		int(opened.Uid) != expectedUID || os.FileMode(opened.Mode).Perm() != mode.Perm() {
		return false
	}
	*result = opened
	return true
}

// finalEntryMatches opens the committed name anchored and without following
// links, and accepts only the object this writer created: same device and
// inode, still a regular file with one link, the same owner and mode.
func finalEntryMatches(dir *os.File, name string, written *unix.Stat_t) bool {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	return unix.Fstat(fd, &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Nlink == 1 &&
		stat.Dev == written.Dev && stat.Ino == written.Ino && stat.Uid == written.Uid &&
		os.FileMode(stat.Mode).Perm() == os.FileMode(written.Mode).Perm()
}

// A replacement can appear between stat and unlink; Linux has no unlink-by-inode.
// Root unlinks one fixed single-component name relative to its directory fd; unlinkat never follows a link.
// The daemon can swap it only if it can already remove names there, so root removing it gives nothing it lacked.
func unlinkEntryIfSame(dir *os.File, name string, device uint64, inode uint64) {
	var stat unix.Stat_t
	if unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil && uint64(stat.Dev) == device && uint64(stat.Ino) == inode {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
	}
}

func createTempAt(dir *os.File, prefix string) (string, int, error) {
	for attempt := 0; attempt < 8; attempt++ {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", -1, err
		}
		name := prefix + hex.EncodeToString(random[:])
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err == nil {
			return name, fd, nil
		}
		if !errors.Is(err, unix.EEXIST) {
			return "", -1, err
		}
	}
	return "", -1, errors.New("create unique temporary file")
}

func cleanupDesiredTemps(dir *os.File) {
	cleanupDesiredTempsOwnedBy(dir, os.Geteuid())
}

func cleanupDesiredTempsOwnedBy(dir *os.File, expectedUID int) {
	dupFD, err := unix.Dup(int(dir.Fd()))
	if err != nil {
		return
	}
	reader := os.NewFile(uintptr(dupFD), "data directory")
	// One bounded batch prevents a daemon-filled directory from turning a
	// privileged policy change into an unbounded scan.
	names, err := reader.Readdirnames(256)
	_ = reader.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	for _, name := range names {
		if validDesiredTempName(name) {
			var stat unix.Stat_t
			if unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil && tempEntryRemovable(&stat, uint32(expectedUID)) {
				unlinkEntryIfSame(dir, name, uint64(stat.Dev), uint64(stat.Ino))
			}
		}
	}
}

func tempEntryRemovable(stat *unix.Stat_t, expectedUID uint32) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Nlink == 1 && stat.Uid == expectedUID
}

func validDesiredTempName(name string) bool {
	const prefix = ".updates-"
	if len(name) != len(prefix)+32 || !strings.HasPrefix(name, prefix) {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(name, prefix))
	return err == nil
}
