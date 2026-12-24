package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/storage"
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
	for _, backup := range result.Backups {
		fmt.Fprintf(stdout, "Backup retained: %s\n", backup)
	}
	fmt.Fprintln(stdout, "WARNING: Keep the old server off permanently. Two running nodes with one identity confuse the mesh.")
	fmt.Fprintln(stdout, "Data directories were not touched; headers and indexes rebuild as on a fresh node.")
	return nil
}

func importIdentity(opts identityImportOptions, passphrase []byte, confirmation io.Reader, output io.Writer) (identityImportResult, error) {
	var result identityImportResult
	if !identityPassphraseLongEnough(passphrase) {
		return result, fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
	}
	raw, _, err := readIdentityRegular(opts.Bundle, "identity bundle", identityMaxBundleSize)
	if err != nil {
		return result, err
	}
	defer wipeBytes(raw)
	payload, err := openIdentityPayload(raw, passphrase)
	if err != nil {
		return result, err
	}
	defer wipeIdentityPayload(payload)
	currentConfig, currentEnv, err := readDeployedIdentity(payload.Node)
	if err != nil {
		return result, fmt.Errorf("%w; run anvil deploy --nodes %s --mode %s first", err, payload.Node, payload.Mode)
	}
	defer wipeBytes(currentConfig)
	defer wipeBytes(currentEnv)
	deployedCfg, err := validateIdentityConfig(currentConfig, canonicalIdentityConfigPath(payload.Node), false)
	if err != nil {
		return result, fmt.Errorf("deployed node config: %w", err)
	}
	deployedMode := normalizedIdentityMode(deployedCfg.Node.Mode)
	if deployedMode != payload.Mode {
		return result, fmt.Errorf("node mode mismatch: bundle is %s but deployed node is %s; run anvil deploy --nodes %s --mode %s first", payload.Mode, deployedMode, payload.Node, payload.Mode)
	}
	currentValues, _, err := parseIdentityEnv(currentEnv, true)
	if err != nil {
		return result, errors.New("deployed node env has no valid identity")
	}
	defer currentValues.wipe()
	currentWIF := currentValues.WIF
	defer wipeBytes(currentWIF)
	currentPub, err := identityPublicKey(currentWIF)
	if err != nil {
		return result, errors.New("deployed node env has an invalid identity")
	}
	importedConfig := findIdentityFile(payload.Files, canonicalIdentityConfigPath(payload.Node))
	// This server's own layout (data directory, listen addresses, TLS paths,
	// sites file, transaction folder) stands: only the bundle's other
	// settings replace the deployed ones.
	keptHostLocal, bundleHostLocal := []string(nil), []string(nil)
	if merged, kept, unchanged, mergeErr := keepHostLocalSettings(currentConfig, importedConfig.Contents); mergeErr == nil {
		for i := range payload.Files {
			if payload.Files[i].Path == importedConfig.Path {
				wipeBytes(payload.Files[i].Contents)
				payload.Files[i].Contents = merged
				importedConfig = payload.Files[i]
			}
		}
		keptHostLocal, bundleHostLocal = kept, unchanged
	}
	differences, err := identitySettingsDiff(currentConfig, importedConfig.Contents)
	if err != nil {
		return result, errors.New("compare deployed and bundled settings")
	}
	// The bundle may come from a bigger disk: its storage cap must fit this one,
	// as at every other place a cap is written.
	sitesTarget := ""
	if importedCfg, cfgErr := validateIdentityConfig(importedConfig.Contents, canonicalIdentityConfigPath(payload.Node), false); cfgErr == nil {
		if err := storage.CheckCap(storage.OptionsFromConfig(importedCfg)); err != nil {
			return result, fmt.Errorf("bundled settings refused; no files changed: %w", err)
		}
	}
	// The sites file goes only where the DEPLOYED config names it (read before
	// the merge), else the canonical path. The bundle never chooses a target,
	// whatever form its value has.
	if kept := deployedCfg.Gateway.SitesFile; filepath.IsAbs(kept) && kept != filepath.Join(identityCanonicalRoot, "gateway-sites.conf") {
		sitesTarget = filepath.Clean(kept)
	}
	fmt.Fprintf(output, "Identity in file: %s\nIdentity being replaced: %s\nSettings that differ:\n", payload.IdentityPub, currentPub)
	if len(differences) == 0 {
		fmt.Fprintln(output, "  (none)")
	} else {
		for _, name := range differences {
			fmt.Fprintf(output, "  %s\n", name)
		}
	}
	for _, name := range keptHostLocal {
		fmt.Fprintf(output, "Kept this server's own %s.\n", name)
	}
	for _, name := range bundleHostLocal {
		fmt.Fprintf(output, "WARNING: %s comes from the bundle; check that it fits this server.\n", name)
	}
	fmt.Fprintln(output, "The other settings come from the bundle as they are. Import only a bundle you exported from your own server.")
	if findIdentityFile(payload.Files, filepath.Join(identityCanonicalRoot, "gateway-sites.conf")).Path != "" {
		fmt.Fprintln(output, "The gateway sites file is shared by the whole server and will be replaced.")
	}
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
	states, err := snapshotIdentityTargets(payload.Files, sitesTarget, timestamp)
	if err != nil {
		return result, err
	}
	defer wipeIdentityStates(states)
	backups, err := createIdentityBackups(states)
	if err != nil {
		return result, err
	}
	service := serviceName(payload.Node)
	for i, file := range payload.Files {
		mode, modeErr := identityFinalMode(file.Path, file.Contents)
		if modeErr != nil {
			return result, modeErr
		}
		owner, ownerErr := identityTargetOwner(file.Path, mode, states[i].Owner)
		if ownerErr != nil {
			cause := fmt.Errorf("replace settings file %s: %w", file.Path, ownerErr)
			return result, handleIdentityImportFailure(output, cause, states, service, currentConfig, currentPub)
		}
		if err := identityWriteTarget(states[i].Target, file.Contents, mode, owner); err != nil {
			cause := fmt.Errorf("replace settings file %s: %w", file.Path, err)
			return result, handleIdentityImportFailure(output, cause, states, service, currentConfig, currentPub)
		}
	}
	if err := identityRestart(service); err != nil {
		return result, handleIdentityImportFailure(output, fmt.Errorf("restart %s: %w", service, err), states, service, currentConfig, currentPub)
	}
	if err := identityVerify(importedConfig.Contents, payload.IdentityPub); err != nil {
		return result, handleIdentityImportFailure(output, fmt.Errorf("running identity verification: %w", err), states, service, currentConfig, currentPub)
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
	configBytes, _, err := readIdentityRegular(configPath, "deployed node config", identityMaxFileSize)
	if err != nil {
		return nil, nil, fmt.Errorf("target is not deployed: %w", err)
	}
	envBytes, _, err := readIdentityRegular(envPath, "deployed node env", identityMaxFileSize)
	if err != nil {
		wipeBytes(configBytes)
		return nil, nil, fmt.Errorf("target is not deployed: %w", err)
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
