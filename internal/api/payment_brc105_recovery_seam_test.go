package api

// setRecoveryDiskFree makes hasLargeRoom read free space from diskFree.
// The fail-on-base run (4851987d) supplies a no-op of the same name: there
// the step-2 routes never read free space at offer time.
func setRecoveryDiskFree(s *brc105RecoveryStore, diskFree func(string) (int64, error)) {
	s.diskFree = diskFree
}
