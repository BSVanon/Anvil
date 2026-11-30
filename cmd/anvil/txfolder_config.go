package main

import (
	"fmt"
	"os"

	"github.com/BSVanon/Anvil/internal/config"
)

var loadTxFolderFinalConfig = config.LoadBytes

// loadTxFolderConfig reads only the root-configured config file to identify
// data_dir, then drops before Load can inspect any configured folder.
func loadTxFolderConfig(path string) (*config.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	bootstrap, err := config.Parse(data)
	if err != nil {
		return nil, err
	}
	if err := dropTxFolderPrivileges(bootstrap.Node.DataDir); err != nil {
		return nil, err
	}
	return loadTxFolderFinalConfig(data, path)
}
