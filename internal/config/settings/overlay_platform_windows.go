//go:build windows

package settings

import (
	"errors"
	"os"
)

var errSettingsUnsupported = errors.New("settings updates are unsupported on this system")

func openSettingsLock(string) (*os.File, bool, error) {
	return nil, false, errSettingsUnsupported
}

func lockSettingsFile(*os.File) error {
	return errSettingsUnsupported
}

func unlockSettingsFile(*os.File) {}

func fileOwner(string) (int, int, error) {
	return 0, 0, errSettingsUnsupported
}
