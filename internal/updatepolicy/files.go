//go:build linux || darwin

package updatepolicy

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

var (
	ErrDataDirectoryBusy   = errors.New("node data directory busy")
	ErrUnsafeDataDirectory = errors.New("node data directory is unsafe")
	ErrUnsafeStatusDir     = errors.New("root status directory is unsafe")
)

// RootScope names the immutable, root-owned tree within which privileged
// update-policy file operations are allowed. Production uses SystemRootScope;
// tests use an isolated tree owned by the test process.
type RootScope struct {
	Path string
	UID  int
}

var SystemRootScope = RootScope{Path: string(filepath.Separator), UID: 0}

var rootWriteLockedHook func()

func (scope RootScope) ReadDesired(dataDir string, ownerUID int, now time.Time) (Desired, string, error) {
	dir, err := openScopedDir(scope, dataDir, ownerUID, false)
	if err != nil {
		return Desired{}, ReasonUnsafe, ErrUnsafeDataDirectory
	}
	defer dir.Close()
	return readDesiredAt(dir, ownerUID, scope.UID, now)
}

// LockDesired takes the same per-data-directory advisory lock as
// UpdateDesired. The directory is opened through RootScope's anchored,
// no-follow ownership and mode checks before the lock can be acquired.
func (scope RootScope) LockDesired(dataDir string, ownerUID int) (func(), error) {
	dir, err := openScopedDir(scope, dataDir, ownerUID, false)
	if err != nil {
		return nil, ErrUnsafeDataDirectory
	}
	if err := lockDataDirUntil(dir, time.Now()); err != nil {
		dir.Close()
		return nil, err
	}
	return func() {
		unlockDataDir(dir)
		dir.Close()
	}, nil
}

// WriteDesired is the root-side writer. It uses one anchored directory
// descriptor for locking, cleanup, creation, rename, and directory sync.
func (scope RootScope) WriteDesired(dataDir string, desired Desired, uid, _ int, now time.Time) error {
	if err := ValidateDesired(desired, now); err != nil {
		return err
	}
	raw, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	dir, err := openScopedDir(scope, dataDir, uid, false)
	if err != nil {
		return ErrUnsafeDataDirectory
	}
	defer dir.Close()
	if err := lockDataDirUntil(dir, time.Now().Add(5*time.Second)); err != nil {
		return err
	}
	defer unlockDataDir(dir)
	if rootWriteLockedHook != nil {
		rootWriteLockedHook()
	}
	cleanupDesiredTempsOwnedBy(dir, scope.UID)
	return atomicWriteAt(dir, DesiredFileName, ".updates-", raw, 0644, scope.UID, -1)
}

// UpdateDesired is the daemon-side read/modify/write path. It keeps the
// daemon's blocking advisory lock while anchoring all entry operations.
func UpdateDesired(dataDir string, enabled *bool, delay *int64, now time.Time) (Desired, error) {
	var updated Desired
	dir, err := openDaemonDataDir(dataDir, os.Geteuid())
	if err != nil {
		return updated, ErrUnsafeDataDirectory
	}
	defer dir.Close()
	if err := lockDataDir(dir); err != nil {
		return updated, err
	}
	defer unlockDataDir(dir)

	current, reason, _ := readDesiredAt(dir, os.Geteuid(), SystemRootScope.UID, now)
	if reason != ReasonValid {
		current = Desired{DelaySeconds: int64(24 * time.Hour / time.Second)}
	}
	if enabled != nil {
		current.Enabled = *enabled
	}
	if delay != nil {
		current.DelaySeconds = *delay
	}
	current.Generation = nextGeneration(current.Generation)
	current.UpdatedAt = now.Unix()
	if err := ValidateDesired(current, now); err != nil {
		return updated, err
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return updated, err
	}
	cleanupDesiredTempsOwnedBy(dir, os.Geteuid())
	if err := atomicWriteAt(dir, DesiredFileName, ".updates-", raw, 0600, -1, -1); err != nil {
		return updated, err
	}
	return current, nil
}

// ReadDaemonDesired observes the desired policy through the same anchored data
// directory used by UpdateDesired, without taking the write lock or changing
// state. It is safe for the unprivileged daemon doctor report.
func ReadDaemonDesired(dataDir string, now time.Time) (Desired, string, error) {
	dir, err := openDaemonDataDir(dataDir, os.Geteuid())
	if err != nil {
		return Desired{}, ReasonUnsafe, ErrUnsafeDataDirectory
	}
	defer dir.Close()
	return readDesiredAt(dir, os.Geteuid(), SystemRootScope.UID, now)
}

func nextGeneration(current uint64) uint64 {
	if current >= MaxGeneration {
		return MaxGeneration
	}
	return current + 1
}

func (scope RootScope) ReadObserved(path string) (Observed, string, error) {
	var stat unix.Stat_t
	raw, err := readRootFileWithStat(scope, path, 64<<10, &stat)
	if errors.Is(err, os.ErrNotExist) {
		return Observed{}, "observed_missing", nil
	}
	if err != nil {
		return Observed{}, "observed_invalid", errors.New("observed state is unreadable")
	}
	observed, err := ParseObserved(raw)
	if err != nil {
		return Observed{}, "observed_invalid", err
	}
	if observed.Result == "" && observed.EligibleAt == "" && observed.Message == "" {
		scope.readObservedDetail(path, observationIdentityOf(stat), &observed)
	}
	return observed, "", nil
}

func (scope RootScope) WriteObserved(path string, observed Observed) error {
	if _, ok := allowedOutcomes[observed.Outcome]; !ok {
		return errors.New("invalid observed outcome")
	}
	legacy := observed
	legacy.Result, legacy.EligibleAt, legacy.Message = "", "", ""
	if err := observed.validateDetail(); err != nil {
		return err
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		return err
	}
	dir, name, err := openRootFileParent(scope, path, true)
	if err != nil {
		return ErrUnsafeStatusDir
	}
	defer dir.Close()
	var stat unix.Stat_t
	if err := atomicWriteAtWithStat(dir, name, ".status-", raw, 0644, scope.UID, -1, &stat); err != nil {
		return err
	}
	if observed.Result != "" || observed.EligibleAt != "" || observed.Message != "" {
		if err := scope.writeObservedDetail(dir, name, observationIdentityOf(stat), observed); err != nil {
			slog.Warn("could not write automatic update observation detail")
		}
	}
	return nil
}

func (scope RootScope) WriteRootFile(path string, raw []byte, mode os.FileMode) error {
	dir, name, err := openRootFileParent(scope, path, true)
	if err != nil {
		return ErrUnsafeStatusDir
	}
	defer dir.Close()
	return atomicWriteAt(dir, name, rootTempPrefix, raw, mode, scope.UID, -1)
}

// ReadRootFile reads one bounded root-owned regular file without following
// links anywhere below the configured root scope.
func (scope RootScope) ReadRootFile(path string, limit int64) ([]byte, error) {
	return readRootFile(scope, path, limit)
}
