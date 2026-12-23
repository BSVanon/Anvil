package operations

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"golang.org/x/sys/unix"
)

const (
	AdvertRetentionFile          = "declared-adverts.json"
	MaxAdvertRetentionBytes      = 256 << 10
	AdvertRetentionUnavailable   = "advert_retention_unavailable"
	AdvertRetentionUninitialized = "advert_retention_uninitialized"
)

var errAdvertRetention = errors.New(AdvertRetentionUnavailable)
var errAdvertUninitialized = errors.New(AdvertRetentionUninitialized)

type AdvertNames struct {
	Manager string `json:"manager"`
	Service string `json:"service"`
	Removed bool   `json:"removed,omitempty"`
}

type advertRecord struct {
	Version  int               `json:"version"`
	Names    []AdvertNames     `json:"names"`
	Checksum [sha256.Size]byte `json:"checksum"`
}

func advertRetentionPath(dir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(dir)), AdvertRetentionFile)
}

// ReadAdvertRetention returns ENOENT only for an absent record. Other
// failures leave callers without authority to revoke advertisements.
func ReadAdvertRetention(dir string) ([]AdvertNames, error) {
	return readAdvertNames(advertRetentionPath(dir))
}

func readAdvertNames(path string) ([]AdvertNames, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, errAdvertRetention
	}
	f := os.NewFile(uintptr(fd), AdvertRetentionFile)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxAdvertRetentionBytes {
		return nil, errAdvertRetention
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxAdvertRetentionBytes+1))
	if err != nil || len(raw) > MaxAdvertRetentionBytes {
		return nil, errAdvertRetention
	}
	var record advertRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || decoder.Decode(new(any)) != io.EOF ||
		record.Version != 1 || record.Names == nil {
		return nil, errAdvertRetention
	}
	namesJSON, err := json.Marshal(record.Names)
	if err != nil || sha256.Sum256(namesJSON) != record.Checksum {
		return nil, errAdvertRetention
	}
	for _, names := range record.Names {
		if names.Manager == "" && names.Service == "" ||
			names.Manager != "" && !declared.IsManagerName(names.Manager) ||
			names.Service != "" && !declared.IsServiceName(names.Service) {
			return nil, errAdvertRetention
		}
	}
	return record.Names, nil
}

func writeAdvertNames(path string, names []AdvertNames) error {
	namesJSON, err := json.Marshal(names)
	if err != nil {
		return errAdvertRetention
	}
	raw, err := json.Marshal(advertRecord{Version: 1, Names: names, Checksum: sha256.Sum256(namesJSON)})
	if err != nil || len(raw) > MaxAdvertRetentionBytes {
		return errAdvertRetention
	}
	uid, gid, err := dataDirectoryOwner(filepath.Dir(path))
	if err != nil {
		return errAdvertRetention
	}
	if err := sitesfile.AtomicWriteFile(path, raw, 0o600, uid, gid); err != nil {
		return errAdvertRetention
	}
	return nil
}

// LoadWithAdvertRetention serializes the boot load with operator removal.
// Loading can still proceed when retention storage is unavailable. The
// second error tells the caller to keep advertisements until storage recovers.
func LoadWithAdvertRetention(dir string, overlayExisted bool, load func() (State, error), recoverNames ...func() ([]AdvertNames, error)) (loadErr, retentionErr error) {
	loaded := false
	retentionErr = withAdvertRetentionLock(dir, func() error {
		loaded = true
		var state State
		state, loadErr = load()
		if loadErr != nil {
			return nil
		}
		return recordAdvertLoads(dir, state, overlayExisted, recoverNames)
	})
	if !loaded {
		_, loadErr = load()
		return loadErr, errAdvertRetention
	}
	return loadErr, retentionErr
}

func recordAdvertLoads(dir string, state State, overlayExisted bool, recoverNames []func() ([]AdvertNames, error)) error {
	names, err := ReadAdvertRetention(dir)
	creating := errors.Is(err, os.ErrNotExist)
	if creating {
		names = []AdvertNames{}
		if overlayExisted && len(recoverNames) != 0 {
			recovered, err := recoverNames[0]()
			if err != nil {
				return errAdvertRetention
			}
			names = append(names, recovered...)
		}
	} else if err != nil {
		// A damaged retention record must not preserve a stale service
		// binding in the independent journal.
		_ = checkpointAdvertBindings(dir, nil, state)
		return err
	}
	if err := checkpointAdvertBindings(dir, names, state); err != nil {
		return err
	}
	removed, err := ReadAdvertRemovals(dir)
	if err != nil {
		return err
	}
	original := slices.Clone(names)
	names = currentAdvertBindings(names, advertServiceOwners(state))
	names = withoutRemovedAdvertNames(names, removed)
	// A binding that needed repair can become readable after the record exists.
	names = BindRefusedAdvertNames(dir, names)
	seen := make(map[AdvertNames]bool, len(names))
	for _, pair := range names {
		seen[pair] = true
	}
	for _, entry := range state.Loaded {
		pair := AdvertNames{Manager: entry.Manager, Service: entry.Service}
		if !seen[pair] {
			names = append(names, pair)
			seen[pair] = true
		}
	}
	if creating || !slices.Equal(names, original) {
		if err := writeAdvertNames(advertRetentionPath(dir), names); err != nil {
			return err
		}
	}
	if creating && overlayExisted && len(state.Refused) > 0 {
		return errAdvertUninitialized
	}
	return nil
}

func currentAdvertBindings(names []AdvertNames, owners map[string]string) []AdvertNames {
	current := names[:0]
	for _, pair := range names {
		if serviceReassigned(pair, owners) {
			pair.Service = ""
		}
		if pair.Manager != "" || pair.Service != "" {
			current = append(current, pair)
		}
	}
	return current
}

func withoutRemovedAdvertNames(names, removed []AdvertNames) []AdvertNames {
	managers, services := make(map[string]bool), make(map[string]bool)
	for _, pair := range removed {
		managers[pair.Manager] = true
		services[pair.Service] = true
	}
	return slices.DeleteFunc(names, func(pair AdvertNames) bool {
		return pair.Manager != "" && managers[pair.Manager] ||
			pair.Service != "" && services[pair.Service]
	})
}

type AdvertRetentionWarning struct {
	Topic string
	Code  string
}

func AdvertRetentionWarnings(dir string, state State) []AdvertRetentionWarning {
	lock, lockErr := os.Lstat(advertRetentionPath(dir) + ".lock")
	if lockErr == nil && !lock.Mode().IsRegular() || lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
		return []AdvertRetentionWarning{{Code: AdvertRetentionUnavailable}}
	}
	removed, removeErr := ReadAdvertRemovals(dir)
	if removeErr != nil {
		return []AdvertRetentionWarning{{Code: AdvertRetentionUnavailable}}
	}
	names, err := ReadAdvertRetention(dir)
	if errors.Is(err, os.ErrNotExist) {
		if len(state.Refused) != 0 {
			return []AdvertRetentionWarning{{Code: AdvertRetentionUninitialized}}
		}
		return nil
	}
	if err != nil {
		return []AdvertRetentionWarning{{Code: AdvertRetentionUnavailable}}
	}
	active := make(map[string]bool, len(state.Loaded)+len(removed))
	for _, pair := range removed {
		active[pair.Manager] = true
	}
	for _, entry := range state.Loaded {
		active[entry.Manager] = true
	}
	refused := make(map[string]string, len(state.Refused))
	for _, entry := range state.Refused {
		refused[strings.TrimSuffix(entry.File, ".json")] = entry.Code
	}
	saved, _ := readAdvertNames(advertRemovalPath(dir))
	bindings := append(slices.Clone(names), saved...)
	var warnings []AdvertRetentionWarning
	seen := make(map[string]bool)
	for _, pair := range names {
		if pair.Manager == "" || active[pair.Manager] || seen[pair.Manager] {
			continue
		}
		code := refused[pair.Manager]
		if code == "" {
			code = refused[""]
		}
		if code == "" {
			code = "declaration_not_loaded"
		}
		warnings = append(warnings, AdvertRetentionWarning{Topic: pair.Manager, Code: code})
		if refused[pair.Manager] != "" && requiresAdvertBindingRepair(pair.Manager, dir, names, bindings) {
			warnings = append(warnings, AdvertRetentionWarning{Topic: pair.Manager, Code: AdvertRetentionUnavailable})
		}
		seen[pair.Manager] = true
	}
	return warnings
}
