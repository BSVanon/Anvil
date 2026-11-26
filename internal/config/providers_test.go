package config

import (
	"strings"
	"testing"
)

func TestLoadProvidersDefaultOrder(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"whatsonchain", "bananablocks", "bitails"}
	got := cfg.Providers.Order
	if len(got) != len(want) {
		t.Fatalf("got order %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got order %v, want %v", got, want)
		}
	}
}

func TestLoadProvidersExplicitOrder(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), `
[providers]
order = ["bitails", "whatsonchain"]
`))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Providers.Order
	if len(got) != 2 || got[0] != "bitails" || got[1] != "whatsonchain" {
		t.Fatalf("got order %v, want [bitails whatsonchain]", got)
	}
}

func TestLoadProvidersEmptyOrderIsAnError(t *testing.T) {
	_, err := Load(writeTestConfig(t, t.TempDir(), "[providers]\norder = []\n"))
	if err == nil || !strings.Contains(err.Error(), "order") {
		t.Fatalf("expected an order error, got %v", err)
	}
}

func TestLoadProvidersUnknownNameIsAnError(t *testing.T) {
	_, err := Load(writeTestConfig(t, t.TempDir(), `[providers]
order = ["whatsonchain", "not-a-real-provider"]
`))
	if err == nil || !strings.Contains(err.Error(), "not-a-real-provider") {
		t.Fatalf("expected an unknown-provider error, got %v", err)
	}
}

func TestLoadProvidersDuplicateNameIsAnError(t *testing.T) {
	_, err := Load(writeTestConfig(t, t.TempDir(), `[providers]
order = ["whatsonchain", "bitails", "whatsonchain"]
`))
	if err == nil || !strings.Contains(err.Error(), "whatsonchain") {
		t.Fatalf("expected a duplicate-provider error, got %v", err)
	}
}

func TestLoadProvidersBaseURLOverrides(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), `
[providers]
whatsonchain_url = "https://woc.example.test"
bananablocks_url = "https://bb.example.test"
bitails_url = "https://bt.example.test"
`))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers
	if p.WhatsOnChainURL != "https://woc.example.test" || p.BananaBlocksURL != "https://bb.example.test" || p.BitailsURL != "https://bt.example.test" {
		t.Fatalf("got %+v", p)
	}
}

func TestLoadProvidersInvalidBaseURLIsAnError(t *testing.T) {
	for key, body := range map[string]string{
		"whatsonchain_url": "[providers]\nwhatsonchain_url = \"not a url\"\n",
		"bananablocks_url": "[providers]\nbananablocks_url = \"ftp://wrong-scheme.example.test\"\n",
		"bitails_url":      "[providers]\nbitails_url = \"https://\"\n",
	} {
		t.Run(key, func(t *testing.T) {
			_, err := Load(writeTestConfig(t, t.TempDir(), body))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("expected a %s error, got %v", key, err)
			}
		})
	}
}
