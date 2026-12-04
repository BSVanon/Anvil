package settings

// WriteCheck vets a settings write that parsed cleanly. keys are the keys the
// write sets or unsets; effective is the parsed configuration the write
// would produce. A non-nil error refuses the write before anything is
// committed. It runs under the settings lock, for checks that depend on the
// machine (such as free disk) rather than on the TOML alone.
type WriteCheck func(keys []string, effective any) error

// WithWriteCheck makes every mutation through s (Set, Unset, Patch and base
// edits) pass check before it is committed, and returns s.
func (s *Store) WithWriteCheck(check WriteCheck) *Store {
	s.writeCheck = check
	return s
}

// keysCheck adapts the store's write check to the effective-value hook the
// overlay update takes, combined with an optional extra check.
func (s *Store) keysCheck(keys []string, extra func(any) error) func(any) error {
	if s.writeCheck == nil {
		return extra
	}
	return func(effective any) error {
		if extra != nil {
			if err := extra(effective); err != nil {
				return err
			}
		}
		return s.writeCheck(keys, effective)
	}
}

// checkBaseWrite runs the store's write check against a base edit, with the
// overlay merged in as the running node would read it.
func (s *Store) checkBaseWrite(keys []string, base, overlay []byte) error {
	if s.writeCheck == nil {
		return nil
	}
	merged, err := MergeText(base, overlay, s.schema)
	if err != nil {
		return err
	}
	effective, err := s.parse(merged)
	if err != nil {
		return err
	}
	return s.writeCheck(keys, effective)
}
