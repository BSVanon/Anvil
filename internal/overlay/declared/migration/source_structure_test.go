package migration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompiledTradingTopicNamesDoNotRemainInProductionGo(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		"tm_dex_swap", "tm_ordlock_listings", "tm_ordlock_buy_vaults",
		"ls_dex_swap", "ls_ordlock_listings", "ls_ordlock_buy_vaults",
		"DEXSwapTopicName", "OrdLockTopicName", "OrdLockBuyTopicName",
		"DEXSwapLookupServiceName", "OrdLockLookupServiceName", "OrdLockBuyLookupServiceName",
	}
	migrationDir := filepath.Join(root, "internal", "overlay", "declared", "migration") + string(filepath.Separator)
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "vendor" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, migrationDir) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, name := range forbidden {
			if strings.Contains(string(data), name) {
				t.Errorf("%s names removed trading code with %q", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
