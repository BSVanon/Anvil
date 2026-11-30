package settings

import (
	"fmt"
	"os"
	"path/filepath"
)

func (s *Store) updateOverlay(edit func(string) (string, error)) error {
	return s.updateOverlayChecked(edit, nil)
}

func (s *Store) updateOverlayChecked(edit func(string) (string, error), check func(any) error) error {
	base, _, dataDir, err := s.readBase()
	if err != nil {
		return err
	}
	return withLock(dataDir, func() error {
		base, err = os.ReadFile(s.basePath)
		if err != nil {
			return fmt.Errorf("read config: %w", err)
		}
		path := filepath.Join(dataDir, OverlayFileName)
		current, err := readOptional(path)
		if err != nil {
			return err
		}
		candidate, err := edit(string(current))
		if err != nil {
			return err
		}
		unchanged := candidate == string(current)
		merged, err := MergeText(base, []byte(candidate), s.schema)
		if err != nil {
			return err
		}
		effective, err := s.parse(merged)
		if err != nil {
			return fmt.Errorf("merged config is invalid: %w", err)
		}
		if check != nil {
			if err := check(effective); err != nil {
				return err
			}
		}
		if unchanged {
			return nil
		}
		return atomicWrite(path, []byte(candidate), 0640, dataDir)
	})
}
