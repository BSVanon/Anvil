package sidecar

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const (
	stateFileName = "sidecar-state.json"
	// Allow the combined legacy data and envelope without increasing the
	// per-entry input limits.
	maxStateFileBytes = 4 * maxSidecarFileBytes
	StateUnreadable   = "ERR_SIDECAR_STATE_UNREADABLE"
	StateDamaged      = "ERR_SIDECAR_STATE_DAMAGED"
	StateMissing      = "ERR_SIDECAR_STATE_MISSING"
	StateMigration    = "ERR_SIDECAR_STATE_MIGRATION"
	StateLock         = "ERR_SIDECAR_STATE_LOCK"
)

type stateError string

func (e stateError) Error() string { return string(e) }

type stateFile struct {
	Entries []Entry
	Keys    map[string]credential
	Backup  string

	droppedHeaders map[string][]string
}

type statePayload struct {
	Version      int                   `json:"version"`
	Registry     json.RawMessage       `json:"registry"`
	Credentials  map[string]credential `json:"credentials"`
	Bindings     [][]string            `json:"bindings"`
	LegacyBackup string                `json:"legacy_backup,omitempty"`
}

type stateEnvelope struct {
	Payload json.RawMessage   `json:"state"`
	Digest  [sha256.Size]byte `json:"sha256"`
}

func statePath(registryPath string) string {
	return filepath.Join(filepath.Dir(registryPath), stateFileName)
}

// The empty marker is independent of the migration archive and contains no
// state. Its directory entry is synced with the first published snapshot.
func stateMarkerExists(path string) bool {
	_, err := os.Lstat(path + ".present")
	return !errors.Is(err, os.ErrNotExist)
}

func stateWasSaved(path string) bool {
	return stateMarkerExists(path) || previouslyMigrated(filepath.Dir(path))
}

func markStateSaved(path string) error {
	marker, err := os.OpenFile(path+".present", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return marker.Close()
}

func readState(path string) (stateFile, fileStamp, error) {
	data, stamp, err := readSidecarBytes(path, true, true, maxStateFileBytes)
	if err != nil {
		return stateFile{}, stamp, stateError(StateUnreadable)
	}
	if stamp == (fileStamp{}) {
		return stateFile{}, stamp, nil
	}
	state, err := decodeState(data)
	return state, stamp, err
}

func decodeState(data []byte) (stateFile, error) {
	bad := stateError(StateDamaged)
	var envelope stateEnvelope
	var payload statePayload
	if !utf8.Valid(data) || json.Unmarshal(data, &envelope) != nil ||
		sha256.Sum256(envelope.Payload) != envelope.Digest ||
		json.Unmarshal(envelope.Payload, &payload) != nil || payload.Version != 1 ||
		(len(payload.Bindings) != int(envelopeBinding) && len(payload.Bindings) != int(bindingKinds)) || !validBackupName(payload.LegacyBackup) || !validCredentials(payload.Credentials) {
		return stateFile{}, bad
	}
	var rows []json.RawMessage
	if json.Unmarshal(payload.Registry, &rows) != nil {
		return stateFile{}, bad
	}
	droppedHeaders := make(map[string][]string)
	entries, err := validateRegistryEntries(rows, droppedHeaders)
	if err != nil {
		var bindingErr *BindingError
		if errors.As(err, &bindingErr) {
			return stateFile{}, errors.Join(bad, bindingErr)
		}
		if errors.Is(err, ErrInvalidHeaders) {
			return stateFile{}, errors.Join(bad, ErrInvalidHeaders)
		}
		if errors.Is(err, ErrInvalidStream) {
			return stateFile{}, errors.Join(bad, ErrInvalidStream)
		}
		return stateFile{}, bad
	}
	if len(entries) != len(payload.Credentials) {
		return stateFile{}, bad
	}
	for _, entry := range entries {
		if !payload.Credentials[entry.Name].matches(entry) {
			return stateFile{}, bad
		}
	}
	for kind, names := range decisionBindingNames(entries) {
		if kind == len(payload.Bindings) && len(names) == 0 {
			continue
		}
		if kind >= len(payload.Bindings) || !slices.Equal(names, payload.Bindings[kind]) {
			return stateFile{}, bad
		}
	}
	return stateFile{Entries: entries, Keys: payload.Credentials, Backup: payload.LegacyBackup, droppedHeaders: droppedHeaders}, nil
}

func (s stateFile) encode() ([]byte, error) {
	registry, err := json.Marshal(storedEntries(s.Entries))
	if err != nil {
		return nil, err
	}
	names := decisionBindingNames(s.Entries)
	slots := names[:]
	if len(names[envelopeBinding]) == 0 {
		slots = slots[:envelopeBinding]
	}
	payload, err := json.Marshal(statePayload{1, registry, s.Keys, slots, s.Backup})
	if err != nil {
		return nil, errSidecarFile
	}
	data, err := json.Marshal(stateEnvelope{payload, sha256.Sum256(payload)})
	if err != nil || len(data)+1 > maxStateFileBytes {
		return nil, errSidecarFile
	}
	return append(data, '\n'), nil
}

type stateWrite func([]byte, func() error) (os.FileInfo, error)

func stateWriter(path string, before func(sitesfile.AtomicWriteStep) error) stateWrite {
	return func(data []byte, check func() error) (os.FileInfo, error) {
		var staged os.FileInfo
		topics := stateEnvelopeTopics(data)
		onStep := func(step sitesfile.AtomicWriteStep) error {
			switch step {
			case sitesfile.AtomicWriteRename:
				// The marker names every new envelope topic before the rename.
				if err := recordMarkerTopics(path, topics, true); err != nil {
					return err
				}
			case sitesfile.AtomicWriteDirSync:
				if err := recordMarkerTopics(path, topics, false); err != nil {
					return err
				}
			}
			if before != nil {
				return before(step)
			}
			return nil
		}
		err := sitesfile.AtomicWriteFileWithSteps(path, data, 0600, -1, -1, check, onStep, func(info os.FileInfo) {
			staged = info
		})
		return staged, err
	}
}

func checkStateVersion(path string, original fileStamp, checkLock func() error) func() error {
	return func() error {
		_, current, err := readSidecarBytes(path, true, true, maxStateFileBytes)
		if err != nil {
			return errSidecarFile
		}
		if current != original {
			return ErrRegistryConflict
		}
		return checkLock()
	}
}

func committedStateStamp(path string, staged os.FileInfo, data []byte) (fileStamp, error) {
	_, stamp, err := readSidecarBytes(path, true, true, maxStateFileBytes)
	if err != nil {
		return fileStamp{}, stateError(StateUnreadable)
	}
	if stamp == (fileStamp{}) {
		return fileStamp{}, stateError(StateMissing)
	}
	stat := staged.Sys().(*syscall.Stat_t)
	if stamp.inode != stat.Ino || stamp.device != uint64(stat.Dev) || stamp.mode != staged.Mode() ||
		stamp.size != staged.Size() || !stamp.modified.Equal(staged.ModTime()) ||
		stamp.digest != sha256.Sum256(data) {
		return fileStamp{}, ErrRegistryConflict
	}
	return stamp, nil
}

func stateCode(err error) string {
	var problem stateError
	if errors.As(err, &problem) {
		return string(problem)
	}
	return ""
}

func (s stateFile) entry(name string) (Entry, bool) {
	for _, entry := range s.Entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return Entry{}, false
}

func (r *Registry) secretForRevision(entry Entry) (string, bool) {
	state, _, err := readState(statePath(r.path))
	if err != nil {
		return "", false
	}
	current, ok := state.entry(entry.Name)
	if !ok || current.revision != entry.revision {
		return "", false
	}
	return state.Keys[entry.Name].Key, true
}
