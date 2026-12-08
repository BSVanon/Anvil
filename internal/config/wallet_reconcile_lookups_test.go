package config

import (
	"strings"
	"testing"
)

// TestWalletReconcileLookupsMinimum: a lookup budget below the fewest that
// examine every kind of row is refused, naming the key; the minimum itself
// loads.
func TestWalletReconcileLookupsMinimum(t *testing.T) {
	for _, lookups := range []string{"1", "4"} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[wallet]\nreconcile_lookups = "+lookups+"\n"))
		if err == nil || !strings.Contains(err.Error(), "wallet.reconcile_lookups must be between 5 and 1000") {
			t.Errorf("reconcile_lookups = %s: error = %v", lookups, err)
		}
	}
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[wallet]\nreconcile_lookups = 5\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Wallet.ReconcileLookups != 5 {
		t.Fatalf("lookups = %d, want 5", cfg.Wallet.ReconcileLookups)
	}
}
