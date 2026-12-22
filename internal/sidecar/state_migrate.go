package sidecar

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

const (
	legacyRegistryName = "sidecars.json"
	legacySecretsName  = "sidecar-secrets.json"
	legacyBindingsName = "sidecar-decision-bindings.json"
	backupPrefix       = "sidecar-v3101-backup-"
	backupTimeLayout   = "20060102T150405.000000000Z"
)

var legacyFiles = [...]string{
	legacyRegistryName, legacySecretsName, legacyBindingsName,
	legacyRegistryName + ".pending-key", legacyRegistryName + ".retired-keys",
}

func validBackupName(name string) bool {
	if name == "" {
		return true
	}
	stamp, ok := strings.CutPrefix(name, backupPrefix)
	parsed, err := time.Parse(backupTimeLayout, stamp)
	return ok && err == nil && parsed.Format(backupTimeLayout) == stamp
}

func legacyPresent(dir string) bool {
	for _, name := range legacyFiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func previouslyMigrated(dir string) bool {
	paths, _ := fs.Glob(os.DirFS(dir), backupPrefix+"*")
	for _, path := range paths {
		name, pending := strings.CutSuffix(path, ".pending")
		if !validBackupName(name) {
			continue
		}
		if !pending {
			return true
		}
		// An empty staging directory can precede the state commit. Once
		// an original has been archived we must never repeat migration.
		files, err := os.ReadDir(filepath.Join(dir, path))
		if len(files) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func legacyBindingCatalog(entries []Entry) BindingCatalog {
	catalog := BindingCatalog{LookupServices: make(map[string]bool), AdmissionTopics: make(map[string]bool)}
	for kind, names := range decisionBindingNames(entries) {
		for _, name := range names {
			if bindingKind(kind) != envelopeBinding {
				[envelopeBinding]map[string]bool{catalog.LookupServices, catalog.AdmissionTopics}[kind][name] = true
			}
		}
	}
	return catalog
}

func (r *Registry) migrationSnapshot() (stateFile, error) {
	saved, err := r.readSavedDecisionBindings()
	if err != nil {
		return stateFile{}, err
	}
	entries, stamp, err := readEntries(r.path)
	if err != nil {
		return stateFile{}, err
	}
	if err := r.validateBindings(entries); err != nil {
		return stateFile{}, err
	}
	intent, err := readKeyIntent(r.path)
	if err != nil {
		return stateFile{}, stateError(StateMigration)
	}
	if stamp == (fileStamp{}) && (intent.Name != "" || hasBindingNames(saved)) {
		return stateFile{}, stateError(StateMigration)
	}
	keys, _, err := r.secrets.readLegacy()
	if err != nil {
		return stateFile{}, stateError(StateMigration)
	}
	retired, err := r.secrets.readRetirements()
	if err != nil {
		return stateFile{}, stateError(StateMigration)
	}
	next := make(map[string]credential, len(entries))
	for _, entry := range entries {
		key := keys[entry.Name]
		wasRetired := retired.contains(entry.Name, key.Key)
		switch {
		case intent.Secret != "" && entry.Name == intent.Name && entry.instance == intent.Instance &&
			retired[entry.Name] != keyDigest(intent.Secret):
			// The legacy registry rename commits the Add. Its instance
			// identifies the new credential even after a wildcard retirement.
			reissued := key.Reissued || wasRetired || retired[entry.Name] == unknownRetiredKey
			key = credential{Key: intent.Secret, Instance: intent.Instance, Reissued: reissued}
		case wasRetired || !key.matches(entry):
			key = credential{Reissued: wasRetired || entry.credentialBound || key.Key != "" || entry.edit != ""}
			if key.Reissued {
				key.Instance = entry.instance
			}
			if key.Key, err = randomHex(32); err != nil {
				return stateFile{}, stateError(StateMigration)
			}
		}
		next[entry.Name] = key
	}
	name := migrationBackupName(filepath.Dir(r.path))
	return stateFile{Entries: entries, Keys: next, Backup: name}, nil
}

func migrationBackupName(dir string) string {
	paths, _ := fs.Glob(os.DirFS(dir), backupPrefix+"*.pending")
	for _, path := range paths {
		name := strings.TrimSuffix(path, ".pending")
		if validBackupName(name) {
			return name
		}
	}
	return backupPrefix + time.Now().UTC().Format(backupTimeLayout)
}

// Record that archival is pending before publishing the state. A completed
// archive can be moved away later without making retired paths active again.
func prepareLegacyArchive(dir, name string) error {
	if name == "" {
		return nil
	}
	pending := filepath.Join(dir, name+".pending")
	bad := stateError(StateMigration)
	if err := os.Mkdir(pending, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return bad
	}
	if info, err := os.Lstat(pending); err != nil || info.Mode() != os.ModeDir|0700 || fsutil.SyncDir(dir) != nil {
		return bad
	}
	return nil
}

// No legacy file moves until the state is durable. Sync each hard link
// before removing its original so a partial archive can be resumed.
func archiveLegacy(dir, name string, check func() error) error {
	if name == "" {
		return nil
	}
	backup := filepath.Join(dir, name)
	pending := backup + ".pending"
	info, err := os.Lstat(pending)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	bad := stateError(StateMigration)
	if err != nil || info.Mode() != os.ModeDir|0700 {
		return bad
	}
	// This also makes a previously unsynced state rename durable before any
	// of the legacy names can disappear.
	if fsutil.SyncDir(dir) != nil {
		return bad
	}
	for _, file := range legacyFiles {
		if check() != nil || archiveLegacyFile(dir, pending, file) != nil {
			return bad
		}
	}
	if check() != nil || os.Rename(pending, backup) != nil || fsutil.SyncDir(dir) != nil {
		return bad
	}
	return nil
}

func archiveLegacyFile(dir, backup, name string) error {
	src, dst := filepath.Join(dir, name), filepath.Join(backup, name)
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode() != 0600 {
		return errSidecarFile
	}
	if err := os.Link(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	saved, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	if !os.SameFile(info, saved) {
		return errSidecarFile
	}
	if err := fsutil.SyncDir(backup); err != nil {
		return err
	}
	return os.Remove(src)
}
