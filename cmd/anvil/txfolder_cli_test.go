//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/txsource"
)

func writeTxFolderCLIConfig(t *testing.T, dataDir, folder string, max int64) string {
	return writeTxFolderCLIConfigWithMin(t, dataDir, folder, max, 1)
}

func writeTxFolderCLIConfigWithMin(t *testing.T, dataDir, folder string, max, min int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "node.toml")
	text := "[node]\ndata_dir = \"" + dataDir + "\"\n[content]\ntx_folder = \"" + folder + "\"\ntx_folder_max_bytes = " + strconv.FormatInt(max, 10) + "\ntx_folder_min_free_bytes = " + strconv.FormatInt(min, 10) + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTxFolderCLIParityAllStatuses(t *testing.T) {
	raw := cliTestTx(1)
	other := cliTestTx(2)
	for _, tc := range []struct {
		name  string
		max   int64
		min   int64
		item  txsource.PutItem
		setup func(t *testing.T, dir string, item txsource.PutItem)
	}{
		{name: "written", max: 1024, min: 1, item: txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw}},
		{name: "exists", max: 1024, min: 1, item: txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw}, setup: putCLIItem},
		{name: "repaired", max: 1024, min: 1, item: txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw}, setup: corruptCLIItem},
		{name: "invalid", max: 1024, min: 1, item: txsource.PutItem{TxID: "invalid", Raw: raw}},
		{name: "mismatch", max: 1024, min: 1, item: txsource.PutItem{TxID: txsource.TxID(other), Raw: raw}},
		{name: "too_large", max: 3, min: 1, item: txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw}},
		{name: "no_space", max: 1024, min: 1 << 62, item: txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directDir := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, directDir, tc.item)
			}
			direct := txsource.NewFolderWriter(directDir, tc.max, uint64(tc.min))
			want, err := direct.Put(tc.item.TxID, tc.item.Raw)
			if err != nil {
				t.Fatal(err)
			}

			dataDir := t.TempDir()
			folder := filepath.Join(dataDir, "transactions")
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, folder, tc.item)
			}
			oldLoad := loadTxFolderInputs
			loadTxFolderInputs = func([]string, int64) ([]txsource.PutItem, []txsource.PutResult, error) {
				return []txsource.PutItem{tc.item}, nil, nil
			}
			t.Cleanup(func() { loadTxFolderInputs = oldLoad })
			value, err := runTxFolder([]string{"add", "-config", writeTxFolderCLIConfigWithMin(t, dataDir, folder, tc.max, tc.min), "input"})
			if err != nil {
				t.Fatal(err)
			}
			got := value.([]txsource.PutResult)
			if len(got) != 1 || got[0].Status != want.Status {
				t.Fatalf("CLI = %#v, writer status = %q", got, want.Status)
			}
		})
	}
}

func putCLIItem(t *testing.T, dir string, item txsource.PutItem) {
	t.Helper()
	w := txsource.NewFolderWriter(dir, 1024, 1)
	if got, err := w.Put(item.TxID, item.Raw); err != nil || got.Status != txsource.StatusWritten {
		t.Fatalf("setup Put = %#v, %v", got, err)
	}
}

func corruptCLIItem(t *testing.T, dir string, item txsource.PutItem) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, item.TxID+".tx"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The CLI derives the same txid and delegates to FolderWriter, so the public
// command's answers stay identical to direct writer calls for each outcome.
func TestTxFolderCLIParity(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
		max  int64
	}{
		{name: "written", raw: cliTestTx(3), max: 1024},
		{name: "too large", raw: cliTestTx(4), max: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directDir := t.TempDir()
			direct := txsource.NewFolderWriter(directDir, tc.max, 1)
			want, err := direct.Put(txsource.TxID(tc.raw), tc.raw)
			if err != nil {
				t.Fatal(err)
			}

			dataDir := t.TempDir()
			folder := filepath.Join(dataDir, "transactions")
			input := filepath.Join(t.TempDir(), "transaction.bin")
			if err := os.WriteFile(input, tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			value, err := runTxFolder([]string{"add", "-config", writeTxFolderCLIConfig(t, dataDir, folder, tc.max), input})
			if err != nil {
				t.Fatal(err)
			}
			got := value.([]txsource.PutResult)
			if len(got) != 1 || got[0].Status != want.Status {
				t.Fatalf("CLI = %#v, writer status = %q", got, want.Status)
			}
		})
	}
}

func TestTxFolderCLIInputCapsBeforeReading(t *testing.T) {
	t.Run("item cap", func(t *testing.T) {
		paths := make([]string, txsource.BatchMaxItems+1)
		if _, _, err := readTxFolderInputs(paths, 1024); !errors.Is(err, txsource.ErrBatchTooLarge) {
			t.Fatalf("item cap error = %v, want %v", err, txsource.ErrBatchTooLarge)
		}
	})
	t.Run("size and batch caps", func(t *testing.T) {
		tooLarge := filepath.Join(t.TempDir(), "too-large")
		if err := os.WriteFile(tooLarge, []byte("four"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldAfterStats := afterTxFolderInputStats
		afterTxFolderInputStats = func() error {
			t.Fatal("advanced past preflight before rejecting stat size")
			return nil
		}
		t.Cleanup(func() { afterTxFolderInputStats = oldAfterStats })
		_, refusals, err := readTxFolderInputs([]string{tooLarge}, 3)
		if err != nil || len(refusals) != 1 || refusals[0].Status != txsource.StatusTooLarge {
			t.Fatalf("size refusal = %#v, %v", refusals, err)
		}

		first := filepath.Join(t.TempDir(), "first")
		second := filepath.Join(t.TempDir(), "second")
		for _, path := range []string{first, second} {
			file, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := file.Truncate(int64(txsource.BatchMaxBytes/2 + 1)); err != nil {
				_ = file.Close()
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := readTxFolderInputs([]string{first, second}, txsource.BatchMaxBytes); !errors.Is(err, txsource.ErrBatchTooLarge) {
			t.Fatalf("batch cap error = %v, want %v", err, txsource.ErrBatchTooLarge)
		}
	})
}

func TestTxFolderCLIRootDropsBeforeFolderWork(t *testing.T) {
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	configPath := writeTxFolderCLIConfig(t, dataDir, folder, 1024)
	oldEUID, oldWalk, oldFstat, oldDrop, oldLoad, oldEnsure := txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop, loadTxFolderFinalConfig, ensureTxFolder
	t.Cleanup(func() {
		txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop, loadTxFolderFinalConfig, ensureTxFolder = oldEUID, oldWalk, oldFstat, oldDrop, oldLoad, oldEnsure
	})
	var calls []string
	txFolderEUID = func() int { return 0 }
	txFolderWalk = func(string) (txFolderDirIdentity, error) {
		calls = append(calls, "walk-data-dir")
		return txFolderDirIdentity{device: 7, inode: 8, uid: 123, gid: 456}, nil
	}
	txFolderDrop = func(gid, uid int) error {
		if gid != 456 || uid != 123 {
			t.Fatalf("drop = gid:%d uid:%d", gid, uid)
		}
		calls = append(calls, "drop")
		return nil
	}
	txFolderFstat = func(_ int, stat *unix.Stat_t) error {
		calls = append(calls, "post-drop-fstat")
		stat.Dev, stat.Ino = 7, 8
		return nil
	}
	loadTxFolderFinalConfig = func(data []byte, path string) (*config.Config, error) {
		calls = append(calls, "load-config")
		return oldLoad(data, path)
	}
	ensureTxFolder = func(string, string) error {
		calls = append(calls, "ensure-folder")
		return nil
	}
	if _, err := runTxFolder([]string{"add", "-config", configPath}); err == nil {
		t.Fatal("add without inputs succeeded")
	}
	want := []string{"walk-data-dir", "drop", "post-drop-fstat", "load-config", "ensure-folder"}
	if len(calls) != len(want) {
		t.Fatalf("call order = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("call order = %v, want %v", calls, want)
		}
	}
}

func TestTxFolderCLIDropFailureDoesNoFolderWork(t *testing.T) {
	dataDir := t.TempDir()
	configPath := writeTxFolderCLIConfig(t, dataDir, filepath.Join(dataDir, "transactions"), 1024)
	oldEUID, oldWalk, oldFstat, oldDrop, oldLoad, oldEnsure := txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop, loadTxFolderFinalConfig, ensureTxFolder
	t.Cleanup(func() {
		txFolderEUID, txFolderWalk, txFolderFstat, txFolderDrop, loadTxFolderFinalConfig, ensureTxFolder = oldEUID, oldWalk, oldFstat, oldDrop, oldLoad, oldEnsure
	})
	txFolderEUID = func() int { return 0 }
	txFolderWalk = func(string) (txFolderDirIdentity, error) {
		return txFolderDirIdentity{device: 7, inode: 8, uid: 123, gid: 456}, nil
	}
	txFolderDrop = func(int, int) error { return errors.New("denied") }
	txFolderFstat = func(int, *unix.Stat_t) error {
		t.Fatal("post-drop fstat after failed privilege drop")
		return nil
	}
	loadTxFolderFinalConfig = func([]byte, string) (*config.Config, error) {
		t.Fatal("config load after failed privilege drop")
		return nil, nil
	}
	ensureTxFolder = func(string, string) error {
		t.Fatal("folder operation after failed privilege drop")
		return nil
	}
	if _, err := runTxFolder([]string{"add", "-config", configPath}); err == nil {
		t.Fatal("drop failure succeeded")
	}
}

func TestTxFolderCLICheckAndList(t *testing.T) {
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	configPath := writeTxFolderCLIConfig(t, dataDir, folder, 1024)
	raw := cliTestTx(5)
	input := filepath.Join(t.TempDir(), "listed.bin")
	if err := os.WriteFile(input, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTxFolder([]string{"add", "-config", configPath, input}); err != nil {
		t.Fatal(err)
	}
	txid := txsource.TxID(raw)
	value, err := runTxFolder([]string{"check", "-config", configPath, txid})
	if err != nil {
		t.Fatal(err)
	}
	checked := value.(txsource.CheckResult)
	if !checked.Exists || !checked.Verified || checked.Size != int64(len(raw)) {
		t.Fatalf("check = %#v", checked)
	}
	value, err = runTxFolder([]string{"list", "-config", configPath, "--limit", "1"})
	if err != nil {
		t.Fatal(err)
	}
	listed := value.([]txsource.FolderEntry)
	if len(listed) != 1 || listed[0].TxID != txid || !listed[0].Verified {
		t.Fatalf("list = %#v", listed)
	}
}
