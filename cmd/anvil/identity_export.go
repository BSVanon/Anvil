package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// Tests replace this root with a temporary deployed-like layout. Bundle
	// paths remain canonical /etc/anvil paths, never temporary host paths.
	identityConfigRoot = identityCanonicalRoot
	identityNow        = time.Now
	identityRootCheck  = func() error {
		if os.Geteuid() != 0 {
			return errors.New("anvil identity must be run as root (use sudo)")
		}
		return nil
	}
)

type identityExportOptions struct {
	Out  string
	Node string
}

type identityExportResult struct {
	Node        string
	Mode        string
	IdentityPub string
	Files       []string
}

func cmdIdentity(args []string) {
	if err := runIdentityCommand(args, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fatal(err.Error())
	}
}

func runIdentityCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: anvil identity export|import ...")
	}
	switch args[0] {
	case "export":
		return runIdentityExport(args[1:], stdin, stdout, stderr)
	case "import":
		return runIdentityImport(args[1:], stdin, stdout, stderr)
	default:
		return fmt.Errorf("unknown identity command %q (want export or import)", args[0])
	}
}

func runIdentityExport(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("identity export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "encrypted output file")
	node := fs.String("node", "", "node name when more than one is deployed")
	passphraseStdin := fs.Bool("passphrase-stdin", false, "read the passphrase from the first line of stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *out == "" {
		return errors.New("usage: anvil identity export --out FILE [--node NAME] [--passphrase-stdin]")
	}
	if err := identityRootCheck(); err != nil {
		return err
	}
	passphrase, err := identityCommandPassphrase(stdin, stderr, *passphraseStdin, true)
	if err != nil {
		return err
	}
	defer wipeBytes(passphrase)
	result, err := exportIdentity(identityExportOptions{Out: *out, Node: *node}, passphrase)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Node: %s\nMode: %s\nIdentity public key: %s\nIncluded files:\n", result.Node, result.Mode, result.IdentityPub)
	for _, path := range result.Files {
		fmt.Fprintf(stdout, "  %s\n", path)
	}
	fmt.Fprintln(stdout, "WARNING: This encrypted file holds the node's private key. Anyone with the file and passphrase controls the node and its funds.")
	fmt.Fprintln(stdout, "WARNING: Wallet records are not included. If this node holds funds, move them before replacing the server.")
	return nil
}

func exportIdentity(opts identityExportOptions, passphrase []byte) (identityExportResult, error) {
	var result identityExportResult
	if !identityPassphraseLongEnough(passphrase) {
		return result, fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
	}
	if opts.Out == "" {
		return result, errors.New("output file is required")
	}
	if _, err := os.Lstat(opts.Out); err == nil {
		return result, fmt.Errorf("refusing to overwrite existing file %s", opts.Out)
	} else if !os.IsNotExist(err) {
		return result, fmt.Errorf("check output path: %w", err)
	}
	node, err := selectIdentityNode(opts.Node)
	if err != nil {
		return result, err
	}
	files, err := collectIdentityFiles(node)
	if err != nil {
		return result, err
	}
	configFile := findIdentityFile(files, canonicalIdentityConfigPath(node))
	mode, err := identityModeFromConfig(configFile.Contents)
	if err != nil {
		wipeIdentityFiles(files)
		return result, err
	}
	envFile := findIdentityFile(files, canonicalIdentityEnvPath(node))
	wif, err := identityWIFInEnv(envFile.Contents)
	if err != nil {
		wipeIdentityFiles(files)
		return result, err
	}
	defer wipeBytes(wif)
	pub, err := identityPublicKey(wif)
	if err != nil {
		wipeIdentityFiles(files)
		return result, err
	}
	payload := &identityPayload{
		Version: identityPayloadVersion, Node: node, Mode: mode,
		IdentityPub: pub, IdentityWIF: append([]byte(nil), wif...),
		CreatedAt: identityNow().UTC(), Files: files,
	}
	defer wipeIdentityPayload(payload)
	if err := validateIdentityPayload(payload); err != nil {
		return result, err
	}
	raw, err := sealIdentityPayload(payload, passphrase)
	if err != nil {
		return result, err
	}
	defer wipeBytes(raw)
	if len(raw) > identityMaxBundleSize {
		return result, errors.New("identity settings are too large to export")
	}
	if err := writeIdentityExport(opts.Out, raw); err != nil {
		return result, err
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	return identityExportResult{Node: node, Mode: mode, IdentityPub: pub, Files: paths}, nil
}

func selectIdentityNode(requested string) (string, error) {
	if requested != "" {
		if !validIdentityNode(requested) {
			return "", errors.New("--node has an invalid name")
		}
		if !identityDeployedFilesExist(requested) {
			return "", fmt.Errorf("node %q is not deployed under %s", requested, identityConfigRoot)
		}
		return requested, nil
	}
	entries, err := os.ReadDir(identityConfigRoot)
	if err != nil {
		return "", fmt.Errorf("read Anvil config directory: %w", err)
	}
	var nodes []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, "node-") && strings.HasSuffix(name, ".env") {
			node := strings.TrimSuffix(strings.TrimPrefix(name, "node-"), ".env")
			if validIdentityNode(node) && identityDeployedFilesExist(node) {
				nodes = append(nodes, node)
			}
		}
	}
	sort.Strings(nodes)
	switch len(nodes) {
	case 0:
		return "", fmt.Errorf("no deployed Anvil node found under %s", identityConfigRoot)
	case 1:
		return nodes[0], nil
	default:
		return "", fmt.Errorf("more than one node is deployed (%s); use --node NAME", strings.Join(nodes, ", "))
	}
}

func identityDeployedFilesExist(node string) bool {
	for _, canonical := range []string{canonicalIdentityEnvPath(node), canonicalIdentityConfigPath(node)} {
		info, err := os.Lstat(identityHostPath(canonical))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func collectIdentityFiles(node string) ([]identityBundleFile, error) {
	// node-<name>.env: deploy writes ANVIL_IDENTITY_WIF here; retain the
	// entire env file so future deploy-managed environment settings survive.
	paths := []string{canonicalIdentityEnvPath(node)}
	// node-<name>.toml: deploy writes all node settings here; gateway peer
	// add/remove also rewrites its marked peer block and derived peer arrays.
	paths = append(paths, canonicalIdentityConfigPath(node))
	// gateway-sites.conf: gateway site add/remove writes this operator allowlist.
	// It is optional and deliberately excludes data-dir registrations and TLS.
	sites := filepath.Join(identityCanonicalRoot, "gateway-sites.conf")
	if info, err := os.Lstat(identityHostPath(sites)); err == nil && info.Mode().IsRegular() {
		paths = append(paths, sites)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect gateway sites file: %w", err)
	} else if err == nil {
		return nil, errors.New("gateway sites path is not a regular file")
	}
	files := make([]identityBundleFile, 0, len(paths))
	for _, canonical := range paths {
		hostPath := identityHostPath(canonical)
		info, err := os.Lstat(hostPath)
		if err != nil {
			wipeIdentityFiles(files)
			return nil, fmt.Errorf("inspect settings file %s: %w", canonical, err)
		}
		if !info.Mode().IsRegular() {
			wipeIdentityFiles(files)
			return nil, fmt.Errorf("settings file %s is not a regular file", canonical)
		}
		contents, err := os.ReadFile(hostPath)
		if err != nil {
			wipeIdentityFiles(files)
			return nil, fmt.Errorf("read settings file %s: %w", canonical, err)
		}
		files = append(files, identityBundleFile{Path: canonical, Mode: uint32(info.Mode().Perm()), Contents: contents})
	}
	return files, nil
}

func writeIdentityExport(path string, raw []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("refusing to overwrite existing file %s", path)
		}
		return fmt.Errorf("create identity export: %w", err)
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("set identity export mode: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		return fmt.Errorf("write identity export: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync identity export: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close identity export: %w", err)
	}
	complete = true
	return nil
}

func identityCommandPassphrase(stdin io.Reader, stderr io.Writer, fromStdin, confirm bool) ([]byte, error) {
	if fromStdin {
		passphrase, err := readIdentityLine(bufio.NewReaderSize(stdin, 4096))
		if err != nil {
			return nil, fmt.Errorf("read passphrase from stdin: %w", err)
		}
		if !identityPassphraseLongEnough(passphrase) {
			wipeBytes(passphrase)
			return nil, fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
		}
		return passphrase, nil
	}
	return readIdentityTerminalPassphrase(stderr, confirm)
}

func readIdentityLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		wipeBytes(line)
		return nil, errors.New("passphrase line is too long")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		wipeBytes(line)
		return nil, err
	}
	raw := line
	line = bytesTrimLineEnding(line)
	result := append([]byte(nil), line...)
	wipeBytes(raw)
	return result, nil
}

func bytesTrimLineEnding(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

func identityHostPath(canonical string) string {
	rel, _ := filepath.Rel(identityCanonicalRoot, canonical)
	return filepath.Join(identityConfigRoot, rel)
}

func findIdentityFile(files []identityBundleFile, path string) identityBundleFile {
	for _, f := range files {
		if f.Path == path {
			return f
		}
	}
	return identityBundleFile{}
}

func wipeIdentityFiles(files []identityBundleFile) {
	for i := range files {
		wipeBytes(files[i].Contents)
	}
}
