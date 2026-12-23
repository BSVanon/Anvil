package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// rootHint is the one line added to a permission error. Node data and a
// config that holds a secret are readable only by the node's account and
// root, so a plain account that gets "permission denied" needs sudo.
const rootHint = "this command reads node data that only the node user and root can read; run it with sudo"

// withRootHint adds rootHint to a permission error when the caller is not
// root. Any other error, and root's own errors, pass through unchanged.
func withRootHint(err error) error {
	if err == nil || !errors.Is(err, fs.ErrPermission) || effectiveUID() == 0 {
		return err
	}
	return fmt.Errorf("%w\n%s", err, rootHint)
}

// loadConfigCLI is config.Load for the operator commands: the same result,
// and a sudo hint when the load fails for lack of permission.
func loadConfigCLI(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err == nil {
		rememberOperatorNode(cfg)
	}
	return cfg, withRootHint(err)
}

// loadOperatorConfigCLI loads the node environment before deriving its operator token.
func loadOperatorConfigCLI(path string) (*config.Config, error) {
	loadEnvFile(path)
	return loadConfigCLI(path)
}

// dataDirReadHint probes one path under the data directory the way the
// command is about to read it. A permission error becomes the hinted error;
// a missing path is not an error here, the command reports that itself.
func dataDirReadHint(path string) error {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return withRootHint(err)
}

// autoStatusReadHint guards `anvil upgrade auto status`: it reads each node's
// desired-policy file in the node's data directory.
func autoStatusReadHint(deps autoUpdateDeps) error {
	if effectiveUID() == 0 {
		return nil
	}
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil {
		return nil // the status command reports a scan failure itself
	}
	for _, target := range targets {
		if hinted := dataDirReadHint(filepath.Join(target.DataDir, updatepolicy.DesiredFileName)); hinted != nil {
			return fmt.Errorf("upgrade auto status: %w", hinted)
		}
	}
	return nil
}

// topicsReadHint guards the topic CLI's read of <data_dir>/topics.
func topicsReadHint(dataDir string) error {
	return dataDirReadHint(filepath.Join(dataDir, "topics"))
}
