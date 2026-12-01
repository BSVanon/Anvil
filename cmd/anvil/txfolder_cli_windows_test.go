//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func writeTxFolderCLIConfig(t *testing.T, dataDir, folder string, max int64) string {
	return writeTxFolderCLIConfigWithMin(t, dataDir, folder, max, 1)
}

func writeTxFolderCLIConfigWithMin(t *testing.T, dataDir, folder string, max, min int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "node.toml")
	text := "[node]\ndata_dir = \"" + dataDir + "\"\n[content]\ntx_folder = \"" + folder + "\"\ntx_folder_max_bytes = " + strconv.FormatInt(max, 10) + "\ntx_folder_min_free_bytes = " + strconv.FormatInt(min, 10) + "\n"
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
