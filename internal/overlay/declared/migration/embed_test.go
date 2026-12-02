package migration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func TestEmbeddedDeclarationsLoadAsMigrationData(t *testing.T) {
	entries, err := FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := FS.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := declared.Parse(data); err != nil {
			t.Fatalf("%s: %v", entry.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dir, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	loaded, refused := declared.LoadDir(dir, nil)
	if len(refused) != 0 || len(loaded) != 3 {
		t.Fatalf("loaded=%d refused=%v, want 3 and none", len(loaded), refused)
	}
}

func TestTradingDeclarationsUseExactPriceAndTokenIndexBounds(t *testing.T) {
	for _, name := range []string{"tm_ordlock_listings.json", "tm_ordlock_buy_vaults.json"} {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Admission struct {
				Rules []struct {
					Checks []struct {
						A   string `json:"a"`
						Max uint64 `json:"max"`
					} `json:"checks"`
				} `json:"rules"`
			} `json:"admission"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		for _, rule := range raw.Admission.Rules {
			found := false
			for _, check := range rule.Checks {
				if check.A == "price_sats" {
					found = true
					if check.Max != uint64(1)<<62 {
						t.Fatalf("%s price max=%d", name, check.Max)
					}
				}
			}
			if !found {
				t.Fatalf("%s rule lacks price bound", name)
			}
		}
		declaration, err := declared.Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, selector := range declaration.Lookup.Selectors {
			if selector.Field != "tokenId" {
				continue
			}
			if selector.Index == nil || selector.Match != "exact" || selector.Normalize != "ascii_lower" {
				t.Fatalf("%s token selector is not an ascii_lower index probe: %+v", name, selector)
			}
		}
	}
}
