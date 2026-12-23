package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// errOwnershipTimeout is the error of a walk that ran past its budget.
var errOwnershipTimeout = errors.New("set data directory ownership: time limit reached; run the same anvil deploy command again to finish it, with a longer --ownership-timeout if the tree is very large")

// deployOwnershipBudget bounds one ownership walk. It is long enough for a
// node tree of tens of millions of files; --ownership-timeout changes it.
var deployOwnershipBudget = 30 * time.Minute

// chownRecursive gives path and everything under it to username and its
// group. A file with several hard links is left as it is and named on
// standard error, so the operator can check where its other links lead.
func chownRecursive(path, username string) error {
	account, err := user.Lookup(username)
	if err != nil {
		return errors.New("set data directory ownership")
	}
	group, err := user.LookupGroup(username)
	if err != nil {
		return errors.New("set data directory ownership")
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(group.Gid)
	if uidErr != nil || gidErr != nil {
		return errors.New("set data directory ownership")
	}
	ctx, cancel := context.WithTimeout(context.Background(), deployOwnershipBudget)
	defer cancel()
	left, err := chownTree(ctx, path, uid, gid)
	reportLinkedFiles(left)
	noteLinkedFiles(left)
	if errors.Is(err, errOwnershipTimeout) {
		return err
	}
	if err != nil {
		return errors.New("set data directory ownership")
	}
	return nil
}

// ownershipBatch is how many directory entries one read returns, so a
// directory of millions of names is never held in memory whole.
const ownershipBatch = 1024

// chownTree gives path and everything under it to uid and gid (-1 leaves one
// unchanged), as "chown -R" does for a tree that holds no links, with these
// differences that make it safe for root to run over a directory another
// user can write:
//
//   - every step is relative to an open directory and refuses to follow a
//     symlink, so a name swapped for a symlink during the walk is never
//     followed out of the tree;
//   - a file with more than one hard link is left as it is and returned,
//     because another link may lead outside the tree and a chown changes the
//     file itself, not the link;
//   - the walk stops with errOwnershipTimeout when ctx ends.
func chownTree(ctx context.Context, path string, uid, gid int) (left []string, err error) {
	walk := &ownershipWalk{ctx: ctx, uid: uid, gid: gid, chown: chownOpenFile}
	return walk.run(path)
}

type ownershipWalk struct {
	ctx      context.Context
	uid, gid int
	// chown changes the file an open descriptor refers to, never a symlink's
	// target. A test replaces it to record which files were touched.
	chown func(fd, uid, gid int) error
	left  []string
}

func chownOpenFile(fd, uid, gid int) error {
	return unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
}

func (w *ownershipWalk) run(path string) ([]string, error) {
	parent, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)
	err = w.entry(parent, filepath.Base(path), path)
	return w.left, err
}

func (w *ownershipWalk) entry(dirfd int, name, display string) error {
	if w.ctx.Err() != nil {
		return errOwnershipTimeout
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return w.directory(fd, name, display)
	}
	if errors.Is(err, unix.ENOENT) {
		return nil // removed during the walk
	}
	if !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
		return err
	}
	return w.leaf(dirfd, name, display)
}

func (w *ownershipWalk) directory(fd int, name, display string) error {
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if err := w.own(fd, &st); err != nil {
		return err
	}
	for {
		names, err := dir.Readdirnames(ownershipBatch)
		for _, child := range names {
			if childErr := w.entry(fd, child, display+"/"+child); childErr != nil {
				return childErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// leaf handles anything that is not a directory, including a symlink, which
// is changed itself and never followed.
func (w *ownershipWalk) leaf(dirfd int, name, display string) error {
	fd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Nlink > 1 && !w.alreadyOwned(&st) {
		w.left = append(w.left, display)
		return nil
	}
	return w.own(fd, &st)
}

func (w *ownershipWalk) alreadyOwned(st *unix.Stat_t) bool {
	return (w.uid < 0 || int(st.Uid) == w.uid) && (w.gid < 0 || int(st.Gid) == w.gid)
}

func (w *ownershipWalk) own(fd int, st *unix.Stat_t) error {
	if w.alreadyOwned(st) {
		return nil
	}
	if err := w.chown(fd, w.uid, w.gid); err != nil {
		return fmt.Errorf("chown: %w", err)
	}
	return nil
}
