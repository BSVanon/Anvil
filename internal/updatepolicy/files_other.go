//go:build !linux && !darwin

package updatepolicy

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Every file operation fails closed with ErrUnsupportedSystem here. The
// errors below exist so callers compile; nothing on this system returns them.
var (
	ErrDataDirectoryBusy   = errors.New("node data directory busy")
	ErrUnsafeDataDirectory = errors.New("node data directory is unsafe")
	ErrUnsafeStatusDir     = errors.New("root status directory is unsafe")
)

type RootScope struct {
	Path string
	UID  int
}

var SystemRootScope = RootScope{Path: string(filepath.Separator), UID: 0}

func (RootScope) ReadDesired(string, int, time.Time) (Desired, string, error) {
	return Desired{}, ReasonUnsafe, ErrUnsupportedSystem
}

func (RootScope) LockDesired(string, int) (func(), error) {
	return nil, ErrUnsupportedSystem
}

func (RootScope) WriteDesired(string, Desired, int, int, time.Time) error {
	return ErrUnsupportedSystem
}

func UpdateDesired(string, *bool, *int64, time.Time) (Desired, error) {
	return Desired{}, ErrUnsupportedSystem
}

func (RootScope) ReadObserved(string) (Observed, string, error) {
	return Observed{}, "observed_invalid", ErrUnsupportedSystem
}

func (RootScope) WriteObserved(string, Observed) error {
	return ErrUnsupportedSystem
}

func (RootScope) WriteRootFile(string, []byte, os.FileMode) error {
	return ErrUnsupportedSystem
}

func (RootScope) ReadRootFile(string, int64) ([]byte, error) {
	return nil, ErrUnsupportedSystem
}

func (RootScope) WriteUnitRecord(string, int, UnitRecord) error {
	return ErrUnsupportedSystem
}

func (RootScope) ReadUnitRecord(string, int) (UnitRecord, error) {
	return UnitRecord{}, ErrUnsupportedSystem
}

func StatUnitFile(string) (UnitFileFingerprint, error) {
	return UnitFileFingerprint{}, ErrUnsupportedSystem
}

func StatUnitFileForDaemon(string, int, int) (UnitFileFingerprint, error) {
	return UnitFileFingerprint{}, ErrUnsupportedSystem
}
