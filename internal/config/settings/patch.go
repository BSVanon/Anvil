package settings

import "fmt"

// Patch atomically applies a group of overlay assignments and unsets. Each
// assignment must already have been produced by ParseAssignment.
func (s *Store) Patch(assignments []Assignment, unsets []string) ([]Answer, error) {
	return s.PatchChecked(assignments, unsets, nil)
}

// PatchChecked applies Patch only when check accepts the parsed effective
// configuration, while the overlay lock is still held.
func (s *Store) PatchChecked(assignments []Assignment, unsets []string, check func(any) error) ([]Answer, error) {
	specs := keySpecs(s.schema)
	seen := make(map[string]struct{}, len(assignments)+len(unsets))
	answers := make([]Answer, 0, len(assignments)+len(unsets))
	for _, assignment := range assignments {
		spec, ok := specs[assignment.Key]
		if !ok || !spec.assignable {
			return nil, fmt.Errorf("unknown config key %q", assignment.Key)
		}
		if isRootOnlySpec(specs, assignment.Key) {
			return nil, fmt.Errorf("%s is root-only; use --base", assignment.Key)
		}
		if _, duplicate := seen[assignment.Key]; duplicate {
			return nil, fmt.Errorf("duplicate config key %q", assignment.Key)
		}
		seen[assignment.Key] = struct{}{}
		answers = append(answers, Answer{Key: assignment.Key, Applies: Applies(assignment.Key)})
	}
	for _, key := range unsets {
		spec, ok := specs[key]
		if !ok || !spec.assignable {
			return nil, fmt.Errorf("unknown config key %q", key)
		}
		if isRootOnlySpec(specs, key) {
			return nil, fmt.Errorf("%s is root-only; use --base", key)
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("duplicate config key %q", key)
		}
		seen[key] = struct{}{}
		answers = append(answers, Answer{Key: key, Applies: Applies(key)})
	}
	if len(answers) == 0 {
		return nil, fmt.Errorf("settings patch is empty")
	}
	keys := make([]string, 0, len(answers))
	for _, answer := range answers {
		keys = append(keys, answer.Key)
	}
	err := s.updateOverlayChecked(func(text string) (string, error) {
		var err error
		for _, assignment := range assignments {
			text, err = ApplyText(text, assignment)
			if err != nil {
				return "", err
			}
		}
		for _, key := range unsets {
			text, err = UnsetText(text, key)
			if err != nil {
				return "", err
			}
		}
		return text, nil
	}, s.keysCheck(keys, check))
	if err != nil {
		return nil, err
	}
	return answers, nil
}
