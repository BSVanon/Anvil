package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BurntSushi/toml"
)

const (
	OverlayFileName = "settings.toml"
	lockFileName    = "settings.lock"
)

// Layer selects the root-owned base or data-directory overlay.
type Layer string

const (
	BaseLayer    Layer = "base"
	OverlayLayer Layer = "overlay"
)

// Parser validates merged TOML and returns the effective schema value.
type Parser func([]byte) (any, error)

// Answer is returned by mutating calls and is shared with the admin API.
type Answer struct {
	Key     string    `json:"key"`
	Applies ApplyMode `json:"applies"`
}

// Store provides get, set, unset and show over one base config.
type Store struct {
	basePath   string
	schema     any
	parse      Parser
	writeCheck WriteCheck // optional; see WithWriteCheck
}

func NewStore(basePath string, schema any, parser Parser) *Store {
	return &Store{basePath: basePath, schema: schema, parse: parser}
}

func (s *Store) Set(key, raw string, layer Layer) (Answer, error) {
	return s.SetAssignment(key+"="+raw, layer)
}

func (s *Store) SetAssignment(text string, layer Layer) (Answer, error) {
	assignment, err := ParseAssignment(s.schema, text)
	if err != nil {
		return Answer{}, err
	}
	specs := keySpecs(s.schema)
	if layer == OverlayLayer && isRootOnlySpec(specs, assignment.Key) {
		return Answer{}, fmt.Errorf("%s is root-only; use --base", assignment.Key)
	}
	if layer == BaseLayer {
		err = s.UpdateBase([]string{assignment.Key}, func(text string) (string, error) {
			return ApplyText(text, assignment)
		})
	} else if layer == OverlayLayer {
		err = s.updateOverlayChecked(func(text string) (string, error) {
			return ApplyText(text, assignment)
		}, s.keysCheck([]string{assignment.Key}, nil))
	} else {
		err = fmt.Errorf("unknown settings layer %q", layer)
	}
	return Answer{Key: assignment.Key, Applies: Applies(assignment.Key)}, err
}

func (s *Store) Unset(key string, layer Layer) (Answer, error) {
	if spec, ok := keySpecs(s.schema)[key]; !ok || !spec.assignable {
		return Answer{}, fmt.Errorf("unknown config key %q", key)
	}
	var err error
	if layer == BaseLayer {
		err = s.UpdateBase([]string{key}, func(text string) (string, error) {
			return UnsetText(text, key)
		})
	} else if layer == OverlayLayer {
		err = s.updateOverlayChecked(func(text string) (string, error) {
			return UnsetText(text, key)
		}, s.keysCheck([]string{key}, nil))
	} else {
		err = fmt.Errorf("unknown settings layer %q", layer)
	}
	return Answer{Key: key, Applies: Applies(key)}, err
}

func (s *Store) Get(key string) (Entry, error) {
	if spec, ok := keySpecs(s.schema)[key]; !ok || !spec.assignable {
		return Entry{}, fmt.Errorf("unknown config key %q", key)
	}
	entries, err := s.Show()
	if err != nil {
		return Entry{}, err
	}
	for _, entry := range entries {
		if entry.Key == key {
			return entry, nil
		}
	}
	return Entry{}, fmt.Errorf("unknown config key %q", key)
}

func (s *Store) readBaseAndOverlay() ([]byte, []byte, error) {
	base, _, dataDir, err := s.readBase()
	if err != nil {
		return nil, nil, err
	}
	overlay, err := readOptional(filepath.Join(dataDir, OverlayFileName))
	return base, overlay, err
}

// ReadConfigured decodes the saved base and overlay into dst without applying
// runtime defaults or normalizing the configured values.
func (s *Store) ReadConfigured(dst any) error {
	base, overlay, err := s.readBaseAndOverlay()
	if err != nil {
		return err
	}
	merged, err := MergeText(base, overlay, s.schema)
	if err != nil {
		return err
	}
	if _, err := s.parse(merged); err != nil {
		return err
	}
	_, err = toml.Decode(string(merged), dst)
	return err
}

func (s *Store) Show() ([]Entry, error) {
	base, overlay, err := s.readBaseAndOverlay()
	if err != nil {
		return nil, err
	}
	merged, err := MergeText(base, overlay, s.schema)
	if err != nil {
		return nil, err
	}
	effective, err := s.parse(merged)
	if err != nil {
		return nil, err
	}
	baseKeys, _ := documentKeys(base, s.schema, false, false)
	overlayKeys, err := documentKeys(overlay, s.schema, true, true)
	if err != nil {
		return nil, err
	}
	baseSet, overlaySet := stringSet(baseKeys), stringSet(overlayKeys)
	keys := KnownKeys(s.schema)
	entries := make([]Entry, 0, len(keys))
	for _, key := range keys {
		source := SourceDefault
		if _, ok := baseSet[key.Name]; ok {
			source = SourceBase
		}
		if _, ok := overlaySet[key.Name]; ok {
			source = SourceOverlay
		}
		value, err := reflectedValue(effective, key.Name)
		if err != nil {
			return nil, err
		}
		entries = append(entries, Entry{Key: key.Name, Value: renderValue(value, key.Name), Source: source, RootOnly: key.RootOnly, Applies: Applies(key.Name)})
	}
	return entries, nil
}

// UpdateBase serializes, validates and atomically commits a custom base edit.
// It exists for compound edits such as gateway peer updates.
func (s *Store) UpdateBase(keys []string, edit func(string) (string, error)) error {
	for _, key := range keys {
		if spec, ok := keySpecs(s.schema)[key]; !ok || !spec.assignable {
			return fmt.Errorf("unknown config key %q", key)
		}
		if key == "node.data_dir" {
			return fmt.Errorf("node.data_dir is tied to the service unit; set it at install with `anvil deploy --set`")
		}
	}
	return sitesfile.WithLock(s.basePath, func() error {
		_, _, dataDir, err := s.readBase()
		if err != nil {
			return err
		}
		return withLockIfDataDirExists(dataDir, func() error {
			base, err := os.ReadFile(s.basePath)
			if err != nil {
				return fmt.Errorf("read config: %w", err)
			}
			overlay, err := readOptional(filepath.Join(dataDir, OverlayFileName))
			if err != nil {
				return err
			}
			overlayKeys, err := documentKeys(overlay, s.schema, true, true)
			if err != nil {
				return err
			}
			shadowed := stringSet(overlayKeys)
			for _, key := range keys {
				if _, ok := shadowed[key]; ok {
					return fmt.Errorf("%s is set in the overlay; unset it there first", key)
				}
			}
			candidate, err := edit(string(base))
			if err != nil {
				return err
			}
			if candidate == string(base) {
				return nil
			}
			candidateParsed, err := s.parse([]byte(candidate))
			if err != nil {
				return fmt.Errorf("candidate config is invalid: %w", err)
			}
			candidateDataDir, err := reflectedValue(candidateParsed, "node.data_dir")
			if err != nil {
				return err
			}
			if value, ok := candidateDataDir.Interface().(string); !ok || value != dataDir {
				return fmt.Errorf("node.data_dir is tied to the service unit; set it at install with `anvil deploy --set`")
			}
			if err := s.validate([]byte(candidate), overlay); err != nil {
				return err
			}
			if err := s.checkBaseWrite(keys, []byte(candidate), overlay); err != nil {
				return err
			}
			info, err := os.Stat(s.basePath)
			if err != nil {
				return fmt.Errorf("stat config: %w", err)
			}
			return atomicWrite(s.basePath, []byte(candidate), info.Mode().Perm(), s.basePath)
		})
	})
}

func (s *Store) validate(base, overlay []byte) error {
	merged, err := MergeText(base, overlay, s.schema)
	if err != nil {
		return err
	}
	if _, err := s.parse(merged); err != nil {
		return fmt.Errorf("merged config is invalid: %w", err)
	}
	return nil
}

func (s *Store) readBase() ([]byte, any, string, error) {
	base, err := os.ReadFile(s.basePath)
	if err != nil {
		return nil, nil, "", fmt.Errorf("read config: %w", err)
	}
	parsed, err := s.parse(base)
	if err != nil {
		return nil, nil, "", err
	}
	value, err := reflectedValue(parsed, "node.data_dir")
	if err != nil {
		return nil, nil, "", err
	}
	dataDir, ok := value.Interface().(string)
	if !ok || strings.TrimSpace(dataDir) == "" {
		return nil, nil, "", fmt.Errorf("node.data_dir is empty")
	}
	return base, parsed, dataDir, nil
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return data, nil
}

func withLock(dataDir string, fn func() error) error {
	path := filepath.Join(dataDir, lockFileName)
	file, created, err := openSettingsLock(path)
	if err != nil {
		return fmt.Errorf("open settings lock: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("settings lock is not a regular file")
	}
	if created || os.Geteuid() == 0 {
		if err := setFileModeAndOwner(file, dataDir, 0660, os.Geteuid(), fileOwner); err != nil {
			return fmt.Errorf("prepare settings lock: %w", err)
		}
	}
	if err := lockSettingsFile(file); err != nil {
		return fmt.Errorf("lock settings: %w", err)
	}
	defer unlockSettingsFile(file)
	return fn()
}

func withLockIfDataDirExists(dataDir string, fn func() error) error {
	info, err := os.Stat(dataDir)
	if os.IsNotExist(err) {
		return fn()
	}
	if err != nil {
		return fmt.Errorf("stat data directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("data directory is not a directory")
	}
	return withLock(dataDir, fn)
}

func atomicWrite(path string, data []byte, mode os.FileMode, ownerPath string) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create settings temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if err := setFileModeAndOwner(tmp, ownerPath, mode, os.Geteuid(), fileOwner); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace settings: %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

type metadataFile interface {
	Chmod(os.FileMode) error
	Chown(int, int) error
}

func setFileModeAndOwner(file metadataFile, ownerPath string, mode os.FileMode, euid int, owner func(string) (int, int, error)) error {
	if err := file.Chmod(mode); err != nil {
		return fmt.Errorf("set settings mode: %w", err)
	}
	if euid != 0 {
		return nil
	}
	uid, gid, err := owner(ownerPath)
	if err != nil {
		return fmt.Errorf("read settings owner: %w", err)
	}
	if err := file.Chown(uid, gid); err != nil {
		return fmt.Errorf("set settings ownership: %w", err)
	}
	return nil
}
