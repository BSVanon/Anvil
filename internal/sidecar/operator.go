package sidecar

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// OperatorEntry is the registry view for operators. The local connection
// details are excluded from its JSON.
type OperatorEntry struct {
	Entry
	OperatorHealth
	Upstream   string `json:"upstream,omitempty"`
	BasePath   string `json:"base_path,omitempty"`
	HealthPath string `json:"health_path,omitempty"`
}

// Diagnostic identifies a configured side-car and its health.
type Diagnostic struct {
	Name string `json:"name"`
	OperatorHealth
}

// OperatorHealth contains only stable health states and codes.
type OperatorHealth struct {
	Health              string     `json:"health"`
	LastChecked         *time.Time `json:"last_checked,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	UnavailableBindings []string   `json:"unavailable_bindings,omitempty"`
	CredentialStatus    string     `json:"credential_status,omitempty"`
}

func (r *Registry) OperatorEntries() []OperatorEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entries := make([]OperatorEntry, 0, len(r.services))
	var secrets map[string]credential
	var retired retiredKeys
	if len(r.services) != 0 {
		var err error
		retired, err = r.secrets.readRetirements()
		if err == nil {
			secrets, _ = r.secrets.read()
		}
	}
	for _, svc := range r.services {
		entry := cloneEntry(svc.entry)
		entry.Upstream, entry.BasePath, entry.HealthPath = "", "", ""
		diagnostic := diagnosticHealth(svc.status)
		key := secrets[entry.Name]
		keyMatches := key.matches(entry) && !retired.contains(entry.Name, key.Key)
		if keyMatches && key.Reissued {
			diagnostic.CredentialStatus = "credential reissued"
		}
		for kind, names := range entry.bindingNames() {
			for _, name := range names {
				binding := r.binding(bindingKind(kind), name)
				if !svc.status.Healthy || !keyMatches || binding == nil || binding.service != svc ||
					binding.pause.Load() > time.Now().UnixNano() {
					diagnostic.UnavailableBindings = append(diagnostic.UnavailableBindings, name)
				}
			}
		}
		entries = append(entries, OperatorEntry{Entry: entry, OperatorHealth: diagnostic})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

func diagnosticHealth(status HealthStatus) OperatorHealth {
	d := OperatorHealth{Health: "unreachable"}
	if !status.LastChecked.IsZero() {
		d.LastChecked = &status.LastChecked
	}
	switch {
	case status.Healthy:
		d.Health = "healthy"
	case status.LastChecked.IsZero():
		d.LastError = "unavailable"
	case status.LastError == "health request timed out":
		d.LastError = "timeout"
	case strings.HasPrefix(status.LastError, "health check returned HTTP "):
		d.Health, d.LastError = "unhealthy", "http_status"
	default:
		d.LastError = "connection"
	}
	return d
}

// OfflineDiagnostics uses a read-only snapshot. Live health and availability
// are unknown when the daemon cannot be queried.
func OfflineDiagnostics(dataDir string) []Diagnostic {
	entries, _, err := readEntries(filepath.Join(dataDir, "sidecars.json"))
	if err != nil {
		return nil
	}
	var result []Diagnostic
	for _, entry := range entries {
		d := Diagnostic{Name: entry.Name, OperatorHealth: diagnosticHealth(HealthStatus{})}
		result = append(result, d)
	}
	return result
}

// LocalSecret takes the registry lock before consulting or changing a key so
// a concurrent removal cannot leave a newly rotated orphan.
func LocalSecret(dataDir, name string, rotate bool) (string, error) {
	if !namePattern.MatchString(name) {
		return "", errors.New("invalid sidecar name")
	}
	path := filepath.Join(dataDir, "sidecars.json")
	secrets := NewSecrets(dataDir)
	var secret string
	err := withSidecarLock(context.Background(), path, rotate, func(bool) error {
		entries, _, err := readEntries(path)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(entries, func(entry Entry) bool { return entry.Name == name })
		if index < 0 {
			return errors.New("sidecar name not configured")
		}
		intent, err := readKeyIntent(path)
		if err != nil || intent.Name == name {
			return errSecrets
		}
		entry := entries[index]
		key, ok := secrets.forEntry(entry)
		if rotate {
			retired, err := secrets.readRetirements()
			if err != nil || retired[name] != "" || entry.credentialBound && !ok {
				return errSecrets
			}
			secret, err = secrets.Rotate(name)
			return err
		}
		secret = key
		if !ok {
			return errSecrets
		}
		return nil
	})
	return secret, err
}

// ValidationReason returns a fixed, operator-safe entry refusal.
func ValidationReason(err error) (string, bool) {
	var invalid *entryRefusal
	if errors.As(err, &invalid) {
		return invalid.reason, true
	}
	return "", false
}

type entryRefusal struct{ reason string }

func (e *entryRefusal) Error() string { return e.reason }

// IsStorageError reports an unavailable registry or credential store.
func IsStorageError(err error) bool {
	return errors.Is(err, errSidecarFile) || errors.Is(err, errSecrets) ||
		errors.Is(err, ErrSavedDecisionBindings)
}
