package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

type identityTargetState struct {
	Canonical string
	Target    string
	Backup    string
	Existed   bool
	Contents  []byte
	Mode      os.FileMode
	Owner     identityOwner
}

var (
	identityWriteTarget = writeIdentityTarget
	identitySitesOwner  = newIdentitySitesOwner
	identityApplyOwner  = applyIdentityOwner
)

// identityFinalMode is the mode a restored file gets. A node TOML that sets a
// secret is 0640 (see identityTargetOwner for its group), as doctor leaves it;
// any other TOML stays 0644.
func identityFinalMode(path string, contents []byte) (os.FileMode, error) {
	switch {
	case strings.HasSuffix(path, ".env"):
		return 0o600, nil
	case strings.HasSuffix(path, ".toml"):
		if tomlSetsSecret(contents) {
			return 0o640, nil
		}
		return 0o644, nil
	case filepath.Base(path) == "gateway-sites.conf":
		return 0o640, nil
	default:
		return 0, fmt.Errorf("no mode policy for %s", path)
	}
}

// snapshotIdentityTargets reads each file's current target. sitesTarget, when
// set, is where this server's own config keeps its gateway sites file, in place
// of the canonical path.
func snapshotIdentityTargets(files []identityBundleFile, sitesTarget, timestamp string) ([]identityTargetState, error) {
	states := make([]identityTargetState, 0, len(files))
	for _, file := range files {
		target := identityHostPath(file.Path)
		if sitesTarget != "" && filepath.Base(file.Path) == "gateway-sites.conf" {
			target = sitesTarget
		}
		state := identityTargetState{Canonical: file.Path, Target: target, Backup: target + ".replaced-" + timestamp}
		if _, err := os.Lstat(state.Backup); err == nil {
			wipeIdentityStates(states)
			return nil, fmt.Errorf("backup path already exists: %s", state.Backup)
		} else if !os.IsNotExist(err) {
			wipeIdentityStates(states)
			return nil, fmt.Errorf("check backup path: %w", err)
		}
		data, info, err := readIdentityRegular(target, file.Path, identityMaxFileSize)
		if os.IsNotExist(identityUnderlyingError(err)) {
			if filepath.Base(file.Path) != "gateway-sites.conf" {
				wipeIdentityStates(states)
				return nil, fmt.Errorf("target is not deployed: %s is missing", filepath.Base(file.Path))
			}
			owner, ownerErr := identitySitesOwner()
			if ownerErr != nil {
				wipeIdentityStates(states)
				return nil, ownerErr
			}
			state.Owner = owner
			states = append(states, state)
			continue
		}
		if err != nil {
			wipeIdentityStates(states)
			return nil, err
		}
		state.Existed, state.Contents, state.Mode = true, data, info.Mode().Perm()
		state.Owner = identityOwnerFromInfo(info)
		if !state.Owner.Valid && identityOwnerRequired() {
			wipeBytes(data)
			wipeIdentityStates(states)
			return nil, errorsOwnerUnavailable()
		}
		states = append(states, state)
	}
	return states, nil
}

// readIdentityRegular wraps path errors; walk the chain for IsNotExist.
func identityUnderlyingError(err error) error {
	for err != nil {
		if os.IsNotExist(err) {
			return err
		}
		err = errors.Unwrap(err)
	}
	return nil
}

func identityOwnerRequired() bool {
	return os.PathSeparator == '/'
}

func createIdentityBackups(states []identityTargetState) ([]string, error) {
	var backups []string
	for i := range states {
		state := &states[i]
		if !state.Existed {
			continue
		}
		if err := writeIdentityBackup(state.Backup, state.Contents, state.Owner); err != nil {
			return backups, fmt.Errorf("back up %s: %w", state.Canonical, err)
		}
		backups = append(backups, state.Backup)
	}
	return backups, nil
}

func writeIdentityTarget(path string, contents []byte, mode os.FileMode, owner identityOwner) error {
	return writeIdentityStaged(path, contents, mode, owner)
}

func writeIdentityStaged(path string, contents []byte, mode os.FileMode, owner identityOwner) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".identity-import-*")
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	tmp := f.Name()
	defer func() { _ = f.Close(); _ = os.Remove(tmp) }()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("secure staging file: %w", err)
	}
	if _, err := f.Write(contents); err != nil {
		return fmt.Errorf("write staging file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync staging file: %w", err)
	}
	if err := identityApplyOwner(f, owner); err != nil {
		return err
	}
	if err := f.Chmod(mode.Perm()); err != nil {
		return fmt.Errorf("chmod staging file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync staging metadata: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close staging file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename staging file: %w", err)
	}
	if err := fsutil.SyncDir(dir); err != nil {
		return fmt.Errorf("sync settings directory: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("verify installed file: %w", err)
	}
	if info.Mode().Perm() != mode.Perm() {
		return fmt.Errorf("installed mode is %04o, want %04o", info.Mode().Perm(), mode.Perm())
	}
	if !identityOwnerMatches(info, owner) {
		return errors.New("installed owner does not match policy")
	}
	return nil
}

func writeIdentityBackup(path string, contents []byte, owner identityOwner) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create backup: %w", err)
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if err := identityApplyOwner(f, owner); err != nil {
		return err
	}
	if _, err := f.Write(contents); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	complete = true
	return fsutil.SyncDir(filepath.Dir(path))
}

func handleIdentityImportFailure(output io.Writer, cause error, states []identityTargetState, service string, oldConfig []byte, oldPub string) error {
	var failures []string
	for i := range states {
		state := &states[i]
		if state.Existed {
			if err := writeIdentityTarget(state.Target, state.Contents, state.Mode, state.Owner); err != nil {
				failures = append(failures, fmt.Sprintf("restore %s: %v", state.Canonical, err))
			}
		} else if err := os.Remove(state.Target); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Sprintf("remove %s: %v", state.Canonical, err))
		}
	}
	if err := identityRestart(service); err != nil {
		failures = append(failures, fmt.Sprintf("restart %s: %v", service, err))
	}
	if err := identityVerify(oldConfig, oldPub); err != nil {
		failures = append(failures, fmt.Sprintf("original identity check: %v", err))
	}
	if len(failures) == 0 {
		fmt.Fprintf(output, "import failed: %v. The previous identity and settings were restored and %s was restarted.\n", cause, service)
		fmt.Fprintf(output, "Original identity check: /status reports %s.\n", oldPub)
		return fmt.Errorf("import failed after successful rollback: %w", cause)
	}
	printIdentityManualRecovery(output, cause, failures, states, service)
	return fmt.Errorf("import failed and automatic rollback failed: %w", cause)
}

func printIdentityManualRecovery(output io.Writer, cause error, failures []string, states []identityTargetState, service string) {
	fmt.Fprintf(output, "\n*** AUTOMATIC ROLLBACK FAILED ***\nImport cause: %v\nRollback errors:\n", cause)
	for _, failure := range failures {
		fmt.Fprintf(output, "  %s\n", failure)
	}
	fmt.Fprintln(output, "Restore every target by hand as root:")
	for _, state := range states {
		fmt.Fprintf(output, "Target: %s\nBackup: %s\n", state.Target, state.Backup)
		if state.Existed {
			fmt.Fprintf(output, "  cp -- %q %q\n  chmod %04o -- %q\n", state.Backup, state.Target, state.Mode.Perm(), state.Target)
			if state.Owner.Valid {
				fmt.Fprintf(output, "  chown %d:%d -- %q\n", state.Owner.UID, state.Owner.GID, state.Target)
			}
		} else {
			fmt.Fprintf(output, "  rm -f -- %q\n", state.Target)
		}
	}
	fmt.Fprintf(output, "  systemctl restart %q\n*** END MANUAL RECOVERY ***\n", service)
}

func wipeIdentityStates(states []identityTargetState) {
	for i := range states {
		wipeBytes(states[i].Contents)
	}
}
