package settings

import (
	"fmt"
	"reflect"
)

// ShowChanged is Show limited to the keys whose effective value differs from
// the default, each with the layer that set it. A key written in a file with
// its default value is not listed.
func (s *Store) ShowChanged() ([]Entry, error) {
	entries, err := s.Show()
	if err != nil {
		return nil, err
	}
	defaults, err := s.defaultValues()
	if err != nil {
		return nil, err
	}
	changed := make([]Entry, 0)
	for _, entry := range entries {
		if entry.Source == SourceDefault {
			continue
		}
		if def, ok := defaults[entry.Key]; ok && reflect.DeepEqual(def, entry.Value) {
			continue
		}
		changed = append(changed, entry)
	}
	return changed, nil
}

// defaultValues renders every key as a config holding only the node's data
// directory would have it, redacted the same way Show redacts.
func (s *Store) defaultValues() (map[string]any, error) {
	_, _, dataDir, err := s.readBase()
	if err != nil {
		return nil, err
	}
	effective, err := s.parse([]byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dataDir)))
	if err != nil {
		return nil, fmt.Errorf("parse defaults: %w", err)
	}
	out := make(map[string]any)
	for _, key := range KnownKeys(s.schema) {
		value, err := reflectedValue(effective, key.Name)
		if err != nil {
			return nil, err
		}
		out[key.Name] = renderValue(value, key.Name)
	}
	return out, nil
}
