package config

import (
	"os"
	"strings"
	"testing"
)

func TestWalletReconcileDefaultsOverridesAndValidation(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Wallet, defaultWalletConfig(); got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	if want := (WalletConfig{NodePostAlarmBlocks: 6, Reconcile: true, ReconcileMinAgeSecs: 3600, ReconcileConflictDepth: 6, ReconcileBatch: 100,
		ReconcileLookups: 50, ReconcileVerdicts: 200, ReconcileWorkers: 4, ReconcileIntervalSecs: 300}); cfg.Wallet != want {
		t.Fatalf("defaults = %+v, want the documented %+v", cfg.Wallet, want)
	}

	cfg, err = Load(writeTestConfig(t, t.TempDir(), "[wallet]\nreconcile = false\nreconcile_min_age_secs = 60\n"+
		"reconcile_conflict_depth = 10\nreconcile_batch = 7\nreconcile_lookups = 9\nreconcile_verdicts = 11\n"+
		"reconcile_workers = 2\nreconcile_interval_secs = 120\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (WalletConfig{NodePostAlarmBlocks: 6, Reconcile: false, ReconcileMinAgeSecs: 60, ReconcileConflictDepth: 10, ReconcileBatch: 7,
		ReconcileLookups: 9, ReconcileVerdicts: 11, ReconcileWorkers: 2, ReconcileIntervalSecs: 120}); cfg.Wallet != want {
		t.Fatalf("overrides = %+v, want %+v", cfg.Wallet, want)
	}

	cfg, err = Load(writeTestConfig(t, t.TempDir(), "[wallet]\nreconcile_batch = 0\nreconcile_conflict_depth = 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Wallet.ReconcileBatch != 100 || cfg.Wallet.ReconcileConflictDepth != 6 {
		t.Fatalf("zero did not take the default: %+v", cfg.Wallet)
	}

	for _, key := range []string{"reconcile_min_age_secs", "reconcile_conflict_depth", "reconcile_batch",
		"reconcile_lookups", "reconcile_verdicts", "reconcile_workers", "reconcile_interval_secs"} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[wallet]\n"+key+" = -1\n"))
		if err == nil || !strings.Contains(err.Error(), "wallet."+key+" must not be negative") {
			t.Errorf("%s = -1: error = %v", key, err)
		}
	}
	for body, key := range map[string]string{
		"reconcile_interval_secs = 59":    "wallet.reconcile_interval_secs",
		"reconcile_workers = 33":          "wallet.reconcile_workers",
		"reconcile_batch = 1001":          "wallet.reconcile_batch",
		"reconcile_conflict_depth = 1001": "wallet.reconcile_conflict_depth",
		"reconcile_conflict_depth = 5":    "wallet.reconcile_conflict_depth",
		"reconcile_conflict_depth = 1":    "wallet.reconcile_conflict_depth",
	} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[wallet]\n"+body+"\n"))
		if err == nil || !strings.Contains(err.Error(), key+" must be between") {
			t.Errorf("%s: error = %v", body, err)
		}
	}
}

func TestWalletReconcileKeysAreDocumented(t *testing.T) {
	for _, path := range []string{"../../docs/operator/settings.md", "../../anvil.example.toml"} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"reconcile", "reconcile_min_age_secs", "reconcile_conflict_depth", "reconcile_batch",
			"reconcile_lookups", "reconcile_verdicts", "reconcile_workers", "reconcile_interval_secs"} {
			needle := key + " ="
			if strings.HasSuffix(path, ".md") {
				needle = "`wallet." + key + "`"
			}
			if !strings.Contains(string(doc), needle) {
				t.Errorf("%s omits wallet.%s", path, key)
			}
		}
	}
}
