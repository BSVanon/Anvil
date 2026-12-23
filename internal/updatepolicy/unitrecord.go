package updatepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sort"
	"strings"
)

// The unit record is root's judgment of one node unit, written into that
// node's data directory so the node's own API can report it. Root never
// reads a record back to decide anything: every root path judges the unit
// afresh from systemd, so a record the daemon user replaced can mislead
// nothing but that node's own API answers.
const (
	UnitRecordFileName = "updates.unit.json"
	MaxUnitRecordSize  = 64 << 10
	UnitRecordVersion  = 1

	UnitRecognized   = "recognized"
	UnitUnrecognized = "unrecognized"

	ReasonUnitChanged   = "unit_changed"
	ReasonUnitUnchecked = "unit_unchecked"

	UnitReasonUnrecognized          = "unrecognized"
	UnitReasonUnitFile              = "unit_file"
	UnitReasonUnitFileValues        = "unit_file_values"
	UnitReasonDropInPaths           = "DropInPaths"
	UnitReasonUnitCheckChanged      = "unit_check_changed"
	UnitReasonUnitQueryFailed       = "unit_query_failed"
	UnitReasonLoadState             = "LoadState"
	UnitReasonFragmentPath          = "FragmentPath"
	UnitReasonNeedDaemonReload      = "NeedDaemonReload"
	UnitReasonUnitFileState         = "UnitFileState"
	UnitReasonUser                  = "User"
	UnitReasonGroup                 = "Group"
	UnitReasonDynamicUser           = "DynamicUser"
	UnitReasonSupplementaryGroups   = "SupplementaryGroups"
	UnitReasonExecStart             = "ExecStart"
	UnitReasonExecStartEx           = "ExecStartEx"
	UnitReasonReadWritePaths        = "ReadWritePaths"
	UnitReasonWorkingDirectory      = "WorkingDirectory"
	UnitReasonProtectSystem         = "ProtectSystem"
	UnitReasonProtectHome           = "ProtectHome"
	UnitReasonNoNewPrivileges       = "NoNewPrivileges"
	UnitReasonPrivateTmp            = "PrivateTmp"
	UnitReasonAmbientCapabilities   = "AmbientCapabilities"
	UnitReasonCapabilityBoundingSet = "CapabilityBoundingSet"
	UnitReasonExecStartPre          = "ExecStartPre"
	UnitReasonExecStartPost         = "ExecStartPost"
	UnitReasonEnvironmentFiles      = "EnvironmentFiles"
	UnitReasonStateDirectory        = "StateDirectory"
	UnitReasonExtensionDirectories  = "ExtensionDirectories"
	UnitReasonBindPaths             = "BindPaths"
	UnitReasonBindReadOnlyPaths     = "BindReadOnlyPaths"
	UnitReasonRootDirectory         = "RootDirectory"
	UnitReasonRootImage             = "RootImage"
	UnitReasonTemporaryFileSystem   = "TemporaryFileSystem"
	UnitReasonMountImages           = "MountImages"

	maxUnitRecordFiles   = 64
	maxUnitRecordDirs    = 256
	maxUnitRecordEntries = 64
	maxUnitReasonLength  = 64
)

// UnitRecognitionReasons is the complete fixed vocabulary root may put in a
// unit record. The daemon may read a replaced record, so it normalizes any
// other value before reporting it.
var UnitRecognitionReasons = map[string]struct{}{
	UnitReasonUnrecognized:          {},
	UnitReasonUnitFile:              {},
	UnitReasonUnitFileValues:        {},
	UnitReasonDropInPaths:           {},
	UnitReasonUnitCheckChanged:      {},
	UnitReasonUnitQueryFailed:       {},
	UnitReasonLoadState:             {},
	UnitReasonFragmentPath:          {},
	UnitReasonNeedDaemonReload:      {},
	UnitReasonUnitFileState:         {},
	UnitReasonUser:                  {},
	UnitReasonGroup:                 {},
	UnitReasonDynamicUser:           {},
	UnitReasonSupplementaryGroups:   {},
	UnitReasonExecStart:             {},
	UnitReasonExecStartEx:           {},
	UnitReasonReadWritePaths:        {},
	UnitReasonWorkingDirectory:      {},
	UnitReasonProtectSystem:         {},
	UnitReasonProtectHome:           {},
	UnitReasonNoNewPrivileges:       {},
	UnitReasonPrivateTmp:            {},
	UnitReasonAmbientCapabilities:   {},
	UnitReasonCapabilityBoundingSet: {},
	UnitReasonExecStartPre:          {},
	UnitReasonExecStartPost:         {},
	UnitReasonEnvironmentFiles:      {},
	UnitReasonStateDirectory:        {},
	UnitReasonExtensionDirectories:  {},
	UnitReasonBindPaths:             {},
	UnitReasonBindReadOnlyPaths:     {},
	UnitReasonRootDirectory:         {},
	UnitReasonRootImage:             {},
	UnitReasonTemporaryFileSystem:   {},
	UnitReasonMountImages:           {},
}

func IsUnitRecognitionReason(reason string) bool {
	_, ok := UnitRecognitionReasons[reason]
	return ok
}

// UnitRecognitionReason returns a fixed safe reason for a value from a
// record that the daemon user may have replaced.
func UnitRecognitionReason(reason string) string {
	if IsUnitRecognitionReason(reason) {
		return reason
	}
	return UnitReasonUnrecognized
}

type UnitRecord struct {
	Version    int                   `json:"version"`
	Service    string                `json:"service"`
	Outcome    string                `json:"outcome"`
	Reason     string                `json:"reason,omitempty"`
	CheckedAt  int64                 `json:"checked_at"`
	Files      []UnitFileFingerprint `json:"files"`
	DropInDirs []UnitDropInDir       `json:"dropin_dirs"`
}

// UnitFileFingerprint identifies a unit file systemd reported: the fragment
// or one drop-in, as the path resolves when systemd reads it.
type UnitFileFingerprint struct {
	Path    string `json:"path"`
	Device  uint64 `json:"device"`
	Inode   uint64 `json:"inode"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
}

// UnitDropInDir is one drop-in directory root considered and the sorted
// `.conf` names it held; an absent directory holds none.
type UnitDropInDir struct {
	Path    string   `json:"path"`
	Entries []string `json:"entries"`
}

var errInvalidUnitRecord = errors.New("unit record is invalid")

func ValidateUnitRecord(record UnitRecord) error {
	if record.Version != UnitRecordVersion || !validUnitToken(record.Service) || record.CheckedAt < 0 {
		return errInvalidUnitRecord
	}
	switch record.Outcome {
	case UnitRecognized:
		if record.Reason != "" || len(record.Files) == 0 {
			return errInvalidUnitRecord
		}
	case UnitUnrecognized:
		if !validUnitToken(record.Reason) {
			return errInvalidUnitRecord
		}
	default:
		return errInvalidUnitRecord
	}
	if record.Files == nil || record.DropInDirs == nil || len(record.Files) > maxUnitRecordFiles || len(record.DropInDirs) > maxUnitRecordDirs {
		return errInvalidUnitRecord
	}
	for _, file := range record.Files {
		if !cleanAbsolute(file.Path) {
			return errInvalidUnitRecord
		}
	}
	seen := make(map[string]bool, len(record.DropInDirs))
	for _, dir := range record.DropInDirs {
		if !cleanAbsolute(dir.Path) || seen[dir.Path] || dir.Entries == nil || len(dir.Entries) > maxUnitRecordEntries ||
			!sort.StringsAreSorted(dir.Entries) {
			return errInvalidUnitRecord
		}
		seen[dir.Path] = true
		for index, entry := range dir.Entries {
			if entry == "" || strings.ContainsRune(entry, '/') || !strings.HasSuffix(entry, ".conf") ||
				(index > 0 && dir.Entries[index-1] == entry) {
				return errInvalidUnitRecord
			}
		}
	}
	return nil
}

func validateRootUnitRecord(record UnitRecord) error {
	if err := ValidateUnitRecord(record); err != nil {
		return err
	}
	if record.Outcome == UnitUnrecognized && !IsUnitRecognitionReason(record.Reason) {
		return errInvalidUnitRecord
	}
	return nil
}

func ParseUnitRecord(raw []byte) (UnitRecord, error) {
	var record UnitRecord
	if len(raw) > MaxUnitRecordSize {
		return UnitRecord{}, errInvalidUnitRecord
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return UnitRecord{}, errInvalidUnitRecord
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return UnitRecord{}, errInvalidUnitRecord
	}
	if err := ValidateUnitRecord(record); err != nil {
		return UnitRecord{}, err
	}
	return record, nil
}

// validUnitToken accepts the short fixed names a record carries: a service
// name or a reason code, never free text, so an API answer that repeats one
// cannot carry anything else.
func validUnitToken(value string) bool {
	if value == "" || len(value) > maxUnitReasonLength {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' || r == '@') {
			return false
		}
	}
	return true
}

func cleanAbsolute(path string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Clean(path) == path
}
