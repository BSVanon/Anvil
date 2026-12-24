package doctor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// RootObservationID is the optional row that says whether this node's root
// observation file is fresh. It is absent when no file exists, so a node
// without the root timer reports exactly as before.
const RootObservationID = "doctor.root_observation"

// The fixed reasons of a doctor.root_observation warning.
const (
	RootObservationStaleReason     = "root_observation_stale"
	RootObservationUntrustedReason = "root_observation_untrusted"
)

const (
	// RootObservationDir is where root writes one observation file per node.
	RootObservationDir = "/run/anvil_doctor"
	// RootObservationVersion is the only file version a reader accepts.
	RootObservationVersion = 1
	// RootObservationMaxBytes caps the file on write and on read.
	RootObservationMaxBytes = 64 << 10
	// RootObservationFreshFor is how old a file may be and still feed rows.
	RootObservationFreshFor = 45 * time.Minute
	// RootObservationFutureSkew is how far ahead of the reader's clock a
	// file may be dated.
	RootObservationFutureSkew = 2 * time.Minute
)

// rootObservedIDs are the root-only rows a root observation carries.
// automatic_update.remediation is not among them: it mutates root-owned state
// and never runs unattended.
var rootObservedIDs = []string{
	"automatic_update.drop_ins", "automatic_update.generation", "automatic_update.node_agreement",
	"automatic_update.observation", "automatic_update.units", "binary.version_match",
	"config.file_secret", "data_dir.private", "process.orphan",
	"systemd.crash_loop", "systemd.private_tmp", "systemd.service_active",
}

// RootObservedIDs returns the IDs a root observation may carry, sorted.
func RootObservedIDs() []string { return slices.Clone(rootObservedIDs) }

func rootObservedID(id string) bool { return slices.Contains(rootObservedIDs, id) }

func rootObservationDefinition() Definition {
	def := check("doctor", RootObservationID,
		"a root observation file exists for this node",
		"ok with age_seconds while the file root wrote for this node is at most 45 minutes old; warn with reason root_observation_stale when it is older or dated more than two minutes ahead; warn with reason root_observation_untrusted when it is not a root-owned regular file that only root can change, of at most 64 KiB, holding a version 1 observation; absent when no file exists",
		enumField("reason", RootObservationStaleReason, RootObservationUntrustedReason), intField("age_seconds"))
	def.Optional = true
	return def
}

// RootObservationKey names one node's file: the first 16 hex characters of
// the SHA-256 of the node's config path exactly as its unit's ExecStart
// names it.
func RootObservationKey(configPath string) string {
	digest := sha256.Sum256([]byte(configPath))
	return hex.EncodeToString(digest[:])[:16]
}

// RootObservationPath is the file for the node whose unit runs it with
// configPath, under dir.
func RootObservationPath(dir, configPath string) string {
	return filepath.Join(dir, RootObservationKey(configPath)+".json")
}

type rootObservationFile struct {
	Version     int      `json:"version"`
	GeneratedAt int64    `json:"generated_at"`
	Results     []Result `json:"results"`
}

var (
	errRootObservationTooLarge = errors.New("root observation exceeds its size cap")
	errRootObservationInvalid  = errors.New("root observation is invalid")
)

// EncodeRootObservation is the file root writes. Each result passes the
// report boundary with the node's secrets; a row outside the root set is
// dropped, so the file holds only fixed IDs, statuses, fixed summaries and
// schema-typed fields.
func EncodeRootObservation(results []Result, secrets []string, now time.Time) ([]byte, error) {
	variants := secretVariants(secrets)
	file := rootObservationFile{Version: RootObservationVersion, GeneratedAt: now.Unix(), Results: make([]Result, 0, len(results))}
	for _, result := range results {
		if !rootObservedID(result.ID) {
			continue
		}
		if safe, ok := sanitizeResult(result, variants); ok {
			file.Results = append(file.Results, safe)
		}
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return nil, err
	}
	if len(raw) > RootObservationMaxBytes {
		return nil, errRootObservationTooLarge
	}
	return raw, nil
}

// decodeRootObservation accepts only the exact version 1 shape with root
// rows the report boundary accepts.
func decodeRootObservation(raw []byte, secrets []string) (int64, []Result, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var file rootObservationFile
	if err := decoder.Decode(&file); err != nil {
		return 0, nil, errRootObservationInvalid
	}
	// Nothing may follow the one object: not a stray "}" or "]", not a
	// second value. Only trailing white space reaches io.EOF.
	if err := decoder.Decode(&json.RawMessage{}); err != io.EOF {
		return 0, nil, errRootObservationInvalid
	}
	if !jsonKeysUnique(raw) {
		return 0, nil, errRootObservationInvalid
	}
	if file.Version != RootObservationVersion || file.GeneratedAt <= 0 || file.Results == nil {
		return 0, nil, errRootObservationInvalid
	}
	variants := secretVariants(secrets)
	results := make([]Result, 0, len(file.Results))
	seen := make(map[string]bool, len(file.Results))
	for _, result := range file.Results {
		if !rootObservedID(result.ID) || seen[result.ID] {
			return 0, nil, errRootObservationInvalid
		}
		seen[result.ID] = true
		safe, ok := sanitizeResult(result, variants)
		if !ok {
			return 0, nil, errRootObservationInvalid
		}
		results = append(results, safe)
	}
	return file.GeneratedAt, results, nil
}

// RootObservationGeneratedAt is the generated_at of a file that decodes as a
// valid observation, so a writer can tell whether a file is newer than its
// own run.
func RootObservationGeneratedAt(raw []byte) (int64, error) {
	generatedAt, _, err := decodeRootObservation(raw, nil)
	return generatedAt, err
}

// jsonKeysUnique is false when any object in raw names a key twice, which
// the decoder would otherwise settle silently with the last value. Keys are
// compared without regard to case, as encoding/json matches field names, so
// "id" and "ID" count as one. raw has already decoded, so its nesting is
// bounded.
func jsonKeysUnique(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	return jsonValueKeysUnique(decoder)
}

func jsonValueKeysUnique(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, nested := token.(json.Delim)
	if !nested {
		return true
	}
	keys := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			token, err := decoder.Token()
			key, isKey := token.(string)
			folded := strings.ToLower(strings.ToUpper(key))
			if err != nil || !isKey || keys[folded] {
				return false
			}
			keys[folded] = true
		}
		if !jsonValueKeysUnique(decoder) {
			return false
		}
	}
	_, err = decoder.Token()
	return err == nil
}

// ReadRootObservation reads the node's own file through scope's checks:
// every directory from the scope root down is owned by the scope's user and
// not group- or other-writable, no link is followed, and the file is a
// regular file owned by that user, not group- or other-writable, and at most
// RootObservationMaxBytes. A fresh file's rows are returned for
// Inputs.RootObservation. rows holds the doctor.root_observation row; both
// are empty when no file exists.
func ReadRootObservation(scope updatepolicy.RootScope, path string, now time.Time, secrets []string) (observed, rows []Result) {
	raw, err := scope.ReadRootFile(path, RootObservationMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []Result{rootObservationWarning(RootObservationUntrustedReason)}
	}
	generatedAt, results, err := decodeRootObservation(raw, secrets)
	if err != nil {
		return nil, []Result{rootObservationWarning(RootObservationUntrustedReason)}
	}
	generated := time.Unix(generatedAt, 0)
	age := now.Sub(generated)
	if generated.After(now.Add(RootObservationFutureSkew)) || age > RootObservationFreshFor {
		return nil, []Result{rootObservationWarning(RootObservationStaleReason)}
	}
	ageSeconds := int64(max(age, 0) / time.Second)
	return results, []Result{{
		ID: RootObservationID, Status: StatusOK, Summary: "the root observation is fresh",
		Fields: map[string]any{"age_seconds": ageSeconds},
	}}
}

func rootObservationWarning(reason string) Result {
	summary := "the root observation is stale"
	if reason == RootObservationUntrustedReason {
		summary = "the root observation file is not trusted"
	}
	return Result{ID: RootObservationID, Status: StatusWarn, Summary: summary, Fields: map[string]any{"reason": reason}}
}
