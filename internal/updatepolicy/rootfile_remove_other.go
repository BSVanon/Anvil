//go:build !linux && !darwin

package updatepolicy

import "time"

func (RootScope) RemoveRootFile(string) error {
	return ErrUnsupportedSystem
}

func (RootScope) RemoveStaleRootTemps(string, time.Duration, time.Time) error {
	return ErrUnsupportedSystem
}
