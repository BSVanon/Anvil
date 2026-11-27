package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var (
	identityRestart = func(service string) error { return applyServiceRestartAndVerify(service) }
	identityVerify  = verifyRunningIdentity
)

type identityImportOptions struct {
	Bundle string
	Yes    bool
}

type identityImportResult struct {
	Node        string
	Mode        string
	IdentityPub string
	ReplacedPub string
	Files       []string
	Backups     []string
}

func runIdentityImport(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: anvil identity import FILE [--passphrase-stdin] [--yes]")
	}
	bundlePath := args[0]
	fs := flag.NewFlagSet("identity import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	passphraseStdin := fs.Bool("passphrase-stdin", false, "read the passphrase from the first line of stdin")
	yes := fs.Bool("yes", false, "replace without typing REPLACE")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: anvil identity import FILE [--passphrase-stdin] [--yes]")
	}
	if err := identityRootCheck(); err != nil {
		return err
	}
	confirmationInput := stdin
	var passphrase []byte
	var err error
	if *passphraseStdin {
		buffered := bufio.NewReaderSize(stdin, 4096)
		passphrase, err = readIdentityLine(buffered)
		confirmationInput = buffered
		if err != nil {
			return fmt.Errorf("read passphrase from stdin: %w", err)
		}
		if !identityPassphraseLongEnough(passphrase) {
			wipeBytes(passphrase)
			return fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
		}
	} else {
		passphrase, err = identityCommandPassphrase(stdin, stderr, false, false)
		if err != nil {
			return err
		}
	}
	defer wipeBytes(passphrase)
	result, err := importIdentity(identityImportOptions{Bundle: bundlePath, Yes: *yes}, passphrase, confirmationInput, stdout)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Imported node %s (%s), identity %s.\n", result.Node, result.Mode, result.IdentityPub)
	fmt.Fprintln(stdout, "WARNING: Keep the old server off permanently. Two running nodes with one identity confuse the mesh.")
	fmt.Fprintln(stdout, "Data directories were not touched; headers and indexes rebuild as on a fresh node.")
	return nil
}

func importIdentity(opts identityImportOptions, passphrase []byte, confirmation io.Reader, output io.Writer) (identityImportResult, error) {
	var result identityImportResult
	if !identityPassphraseLongEnough(passphrase) {
		return result, fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
	}
	bundleFile, err := os.Open(opts.Bundle)
	if err != nil {
		return result, fmt.Errorf("open identity bundle: %w", err)
	}
	defer bundleFile.Close()
	info, err := bundleFile.Stat()
	if err != nil {
		return result, fmt.Errorf("stat identity bundle: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > identityMaxBundleSize {
		return result, errors.New("identity bundle is not a small regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(bundleFile, identityMaxBundleSize+1))
	if err != nil {
		return result, fmt.Errorf("read identity bundle: %w", err)
	}
	if len(raw) > identityMaxBundleSize {
		wipeBytes(raw)
		return result, errors.New("identity bundle is too large")
	}
	defer wipeBytes(raw)
	payload, err := openIdentityPayload(raw, passphrase)
	if err != nil {
		return result, err
	}
	defer wipeIdentityPayload(payload)
	currentConfig, currentEnv, err := readDeployedIdentity(payload.Node)
	if err != nil {
		return result, err
	}
	defer wipeBytes(currentConfig)
	defer wipeBytes(currentEnv)
	deployedMode, err := identityModeFromConfig(currentConfig)
	if err != nil {
		return result, errors.New("deployed node config is not valid")
	}
	if deployedMode != payload.Mode {
		return result, fmt.Errorf("node mode mismatch: bundle is %s but deployed node is %s; run anvil deploy with --mode %s first", payload.Mode, deployedMode, payload.Mode)
	}
	currentWIF, err := identityWIFInEnv(currentEnv)
	if err != nil {
		return result, errors.New("deployed node env has no valid identity")
	}
	defer wipeBytes(currentWIF)
	currentPub, err := identityPublicKey(currentWIF)
	if err != nil {
		return result, errors.New("deployed node env has an invalid identity")
	}
	fmt.Fprintf(output, "Identity in file: %s\nIdentity being replaced: %s\n", payload.IdentityPub, currentPub)
	if !opts.Yes {
		fmt.Fprint(output, "Type REPLACE to continue: ")
		answer, err := readIdentityConfirmation(confirmation)
		if err != nil {
			return result, err
		}
		if answer != "REPLACE" {
			return result, errors.New("replacement not confirmed; no files changed")
		}
	}
	timestamp := identityNow().UTC().Format("20060102T150405.000000000Z")
	backups, err := backupIdentityTargets(payload.Files, timestamp)
	if err != nil {
		return result, err
	}
	for _, file := range payload.Files {
		destination := identityHostPath(file.Path)
		if err := atomicIdentityWrite(destination, file.Contents, os.FileMode(file.Mode)); err != nil {
			return result, fmt.Errorf("replace settings file %s (backups retained): %w", file.Path, err)
		}
	}
	if err := identityRestart(serviceName(payload.Node)); err != nil {
		return result, fmt.Errorf("settings imported but service restart verification failed (backups retained): %w", err)
	}
	importedConfig := findIdentityFile(payload.Files, canonicalIdentityConfigPath(payload.Node))
	if err := identityVerify(importedConfig.Contents, payload.IdentityPub); err != nil {
		return result, fmt.Errorf("settings imported but running identity verification failed (backups retained): %w", err)
	}
	paths := make([]string, 0, len(payload.Files))
	for _, file := range payload.Files {
		paths = append(paths, file.Path)
	}
	return identityImportResult{
		Node: payload.Node, Mode: payload.Mode, IdentityPub: payload.IdentityPub,
		ReplacedPub: currentPub, Files: paths, Backups: backups,
	}, nil
}

func readDeployedIdentity(node string) ([]byte, []byte, error) {
	configPath := identityHostPath(canonicalIdentityConfigPath(node))
	envPath := identityHostPath(canonicalIdentityEnvPath(node))
	for _, path := range []string{configPath, envPath} {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, nil, fmt.Errorf("target is not deployed: %s is missing", filepath.Base(path))
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("target is not deployed: %s is not a regular file", filepath.Base(path))
		}
	}
	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read deployed node config: %w", err)
	}
	envBytes, err := os.ReadFile(envPath)
	if err != nil {
		wipeBytes(configBytes)
		return nil, nil, fmt.Errorf("read deployed node env: %w", err)
	}
	return configBytes, envBytes, nil
}

func readIdentityConfirmation(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("confirmation input is unavailable; no files changed")
	}
	line, err := readIdentityLine(asIdentityBufferedReader(r))
	if err != nil {
		return "", errors.New("read replacement confirmation; no files changed")
	}
	defer wipeBytes(line)
	return string(line), nil
}

func asIdentityBufferedReader(r io.Reader) *bufio.Reader {
	if buffered, ok := r.(*bufio.Reader); ok {
		return buffered
	}
	return bufio.NewReaderSize(r, 4096)
}

func backupIdentityTargets(files []identityBundleFile, timestamp string) ([]string, error) {
	type plannedBackup struct {
		target string
		backup string
		info   os.FileInfo
	}
	var planned []plannedBackup
	for _, file := range files {
		target := identityHostPath(file.Path)
		info, err := os.Lstat(target)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("cannot back up settings file %s", file.Path)
		}
		backup := target + ".replaced-" + timestamp
		if _, err := os.Lstat(backup); err == nil {
			return nil, fmt.Errorf("backup path already exists: %s", backup)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("check backup path: %w", err)
		}
		planned = append(planned, plannedBackup{target: target, backup: backup, info: info})
	}
	backups := make([]string, 0, len(planned))
	for _, plan := range planned {
		contents, err := os.ReadFile(plan.target)
		if err != nil {
			return backups, fmt.Errorf("read settings for backup: %w", err)
		}
		err = writeIdentityBackup(plan.backup, contents, plan.info)
		wipeBytes(contents)
		if err != nil {
			return backups, err
		}
		backups = append(backups, plan.backup)
	}
	return backups, nil
}

func writeIdentityBackup(path string, contents []byte, owner os.FileInfo) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create replacement backup: %w", err)
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("set replacement backup mode: %w", err)
	}
	applyIdentityOwner(f, owner)
	if _, err := f.Write(contents); err != nil {
		return fmt.Errorf("write replacement backup: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync replacement backup: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close replacement backup: %w", err)
	}
	complete = true
	return syncIdentityDir(filepath.Dir(path))
}

func atomicIdentityWrite(path string, contents []byte, mode os.FileMode) (err error) {
	owner, statErr := os.Lstat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	if statErr == nil && !owner.Mode().IsRegular() {
		return errors.New("destination is not a regular file")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".identity-import-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}()
	if err := f.Chmod(mode.Perm()); err != nil {
		return err
	}
	if owner != nil {
		applyIdentityOwner(f, owner)
	} else {
		applyNewSitesOwner(f, path)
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
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncIdentityDir(filepath.Dir(path))
}

func applyIdentityOwner(f *os.File, info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = f.Chown(int(stat.Uid), int(stat.Gid))
	}
}

func applyNewSitesOwner(f *os.File, path string) {
	if filepath.Base(path) != "gateway-sites.conf" {
		return
	}
	if group, err := user.LookupGroup("anvil"); err == nil {
		if gid, err := strconv.Atoi(group.Gid); err == nil {
			_ = f.Chown(-1, gid)
		}
	}
}

func syncIdentityDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
