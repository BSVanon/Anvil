package chainnet

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestDataDirRefusesTheOtherNetwork: a testnet node records testnet in a new
// data dir and starts on it again; a mainnet node refuses that data dir; a
// testnet node refuses a mainnet data dir (chain state, no record); a
// mainnet node never writes the record.
func TestDataDirRefusesTheOtherNetwork(t *testing.T) {
	fresh := t.TempDir()
	if err := CheckDataDir(fresh, Testnet, true); err != nil {
		t.Fatalf("testnet first start: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(fresh, MarkerFile))
	if err != nil || string(raw) != "testnet\n" {
		t.Fatalf("record %q (%v)", raw, err)
	}
	if err := CheckDataDir(fresh, Testnet, true); err != nil {
		t.Fatalf("testnet restart: %v", err)
	}
	if err := CheckDataDir(fresh, Mainnet, true); !errors.Is(err, ErrDataDirNetwork) {
		t.Fatalf("mainnet on a testnet data dir: %v", err)
	}

	mainnetDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(mainnetDir, "headers"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckDataDir(mainnetDir, Mainnet, true); err != nil {
		t.Fatalf("mainnet on its own data dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mainnetDir, MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mainnet node wrote the record: %v", err)
	}
	if err := CheckDataDir(mainnetDir, Testnet, true); !errors.Is(err, ErrDataDirNetwork) {
		t.Fatalf("testnet on a mainnet data dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mainnetDir, MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused testnet start wrote the record")
	}

	readOnly := t.TempDir()
	if err := CheckDataDir(readOnly, Testnet, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(readOnly, MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a check without record wrote the record")
	}

	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, MarkerFile), []byte("regtest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, n := range Networks() {
		if err := CheckDataDir(bad, n, true); !errors.Is(err, ErrDataDirMarker) {
			t.Fatalf("%s on a bad record: %v", n, err)
		}
	}
}

func TestParseNetwork(t *testing.T) {
	for value, want := range map[string]Network{"": Mainnet, "mainnet": Mainnet, " testnet ": Testnet} {
		if got, err := Parse(value); err != nil || got != want {
			t.Fatalf("Parse(%q) = %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"regtest", "main", "test", "TESTNET"} {
		if _, err := Parse(value); !errors.Is(err, ErrUnknownNetwork) {
			t.Fatalf("Parse(%q): %v", value, err)
		}
	}
	if Active().Network != Mainnet {
		t.Fatal("the process network is not mainnet before SetActive")
	}
	t.Cleanup(func() { SetActive(Mainnet) })
	SetActive(Testnet)
	if !IsTestnet() || Active().WireNet != For(Testnet).WireNet {
		t.Fatal("SetActive(Testnet) did not take")
	}
}
