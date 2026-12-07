package config

import (
	"os"
	"strings"
	"testing"
)

func loadARCConfig(t *testing.T, body string) (*Config, error) {
	t.Helper()
	t.Setenv("ANVIL_TAAL_API_KEY", "")
	file, err := os.CreateTemp(t.TempDir(), "arc-*.toml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return Load(file.Name())
}

func TestDefaultBroadcastersFollowLegacySettings(t *testing.T) {
	cfg, err := loadARCConfig(t, "")
	if err != nil {
		t.Fatal(err)
	}
	wantKinds := []string{"arc", "bsv-broadcaster", "whatsonchain", "bitails", "bananablocks"}
	if len(cfg.ARC.Broadcasters) != len(wantKinds) {
		t.Fatalf("default broadcaster count = %d, want %d", len(cfg.ARC.Broadcasters), len(wantKinds))
	}
	for i, kind := range wantKinds {
		if cfg.ARC.Broadcasters[i].Kind != kind {
			t.Fatalf("default entry %d kind = %q, want %q", i, cfg.ARC.Broadcasters[i].Kind, kind)
		}
	}
	if cfg.ARC.Broadcasters[0].URL != defaultARCURL || cfg.ARC.Broadcasters[1].URL != defaultBSVBroadcasterURL {
		t.Fatalf("unexpected leading defaults: %+v", cfg.ARC.Broadcasters[:2])
	}

	cfg, err = loadARCConfig(t, "[arc]\nurl='https://arc.example'\napi_key='primary'\ntaal_enabled=true\ntaal_url='https://taal.example'\ntaal_api_key='secondary'\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ARC.Broadcasters) != 6 || cfg.ARC.Broadcasters[0].URL != "https://arc.example" || cfg.ARC.Broadcasters[1].URL != "https://taal.example" {
		t.Fatalf("legacy primary/TAAL list = %+v", cfg.ARC.Broadcasters)
	}
	if cfg.ARC.Broadcasters[0].APIKey != "primary" || cfg.ARC.Broadcasters[1].APIKey != "secondary" {
		t.Fatal("legacy keys did not flow into their entries")
	}
}

func TestDefaultBroadcastersUseEnvironmentAndProviderOverride(t *testing.T) {
	t.Setenv("ANVIL_TAAL_API_KEY", "from-env")
	file, err := os.CreateTemp(t.TempDir(), "arc-env-*.toml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString("[providers]\nwhatsonchain_url='https://woc.example/base'\n")
	_ = file.Close()
	cfg, err := Load(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ARC.Broadcasters) != 6 || cfg.ARC.Broadcasters[1].URL != DefaultSecondaryARCURL || cfg.ARC.Broadcasters[1].APIKey != "from-env" {
		t.Fatalf("environment TAAL entry = %+v", cfg.ARC.Broadcasters)
	}
	if cfg.ARC.Broadcasters[3].URL != "https://woc.example/base" {
		t.Fatalf("provider override did not flow to WOC entry: %+v", cfg.ARC.Broadcasters[3])
	}
}

func TestExplicitBroadcastersAreTheWholeList(t *testing.T) {
	cfg, err := loadARCConfig(t, "[arc]\n[[arc.broadcasters]]\nkind='whatsonchain'\napi_key='woc-key'\n[[arc.broadcasters]]\nkind='bsv-broadcaster'\nurl='https://broadcast.example'\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ARC.Broadcasters) != 2 || cfg.ARC.Broadcasters[0].URL != defaultWhatsOnChainURL || cfg.ARC.Broadcasters[1].URL != "https://broadcast.example" {
		t.Fatalf("explicit list = %+v", cfg.ARC.Broadcasters)
	}
}

func TestBroadcasterValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"empty", "[arc]\nbroadcasters=[]\n", "1 to 8"},
		{"too many", explicitBroadcasters(9), "1 to 8"},
		{"unknown", "[[arc.broadcasters]]\nkind='other'\nurl='https://example.com'\n", "unknown kind"},
		{"arc URL required", "[[arc.broadcasters]]\nkind='arc'\n", "requires url"},
		{"bsv URL required", "[[arc.broadcasters]]\nkind='bsv-broadcaster'\n", "requires url"},
		{"scheme", "[[arc.broadcasters]]\nkind='arc'\nurl='ftp://secret.example/path'\n", "scheme must"},
		{"host", "[[arc.broadcasters]]\nkind='arc'\nurl='https:path'\n", "host is required"},
		{"query", "[[arc.broadcasters]]\nkind='arc'\nurl='https://example.com?key=do-not-repeat'\n", "must not contain"},
		{"fragment", "[[arc.broadcasters]]\nkind='arc'\nurl='https://example.com#secret'\n", "must not contain"},
		{"userinfo", "[[arc.broadcasters]]\nkind='arc'\nurl='https://user:do-not-repeat@example.com'\n", "userinfo is not allowed"},
		{"duplicate", "[[arc.broadcasters]]\nkind='arc'\nurl='https://one.example/'\n[[arc.broadcasters]]\nkind='arc'\nurl='https://one.example'\n", "duplicates"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := loadARCConfig(t, test.body)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Load error = %v, want text %q", err, test.want)
			}
			if strings.Contains(err.Error(), "do-not-repeat") || strings.Contains(err.Error(), "secret.example") || strings.Contains(err.Error(), "#secret") {
				t.Fatalf("validation error repeated sensitive URL material: %v", err)
			}
		})
	}
}

func TestBroadcasterLegacyConflicts(t *testing.T) {
	_, err := loadARCConfig(t, "[arc]\ntaal_enabled=true\n[[arc.broadcasters]]\nkind='bitails'\n")
	if err == nil || !strings.Contains(err.Error(), "taal_enabled") || !strings.Contains(err.Error(), "broadcasters") {
		t.Fatalf("TAAL conflict = %v", err)
	}
	_, err = loadARCConfig(t, "[arc]\nurl='https://legacy.example'\n[[arc.broadcasters]]\nkind='bitails'\n")
	if err == nil || !strings.Contains(err.Error(), "url") || !strings.Contains(err.Error(), "broadcasters") {
		t.Fatalf("legacy URL conflict = %v", err)
	}
}

func TestDisabledARCBuildsNoBroadcasters(t *testing.T) {
	cfg, err := loadARCConfig(t, "[arc]\nenabled=false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ARC.Broadcasters != nil {
		t.Fatalf("disabled ARC broadcasters = %+v, want none", cfg.ARC.Broadcasters)
	}
}

func explicitBroadcasters(count int) string {
	var body strings.Builder
	for i := 0; i < count; i++ {
		body.WriteString("[[arc.broadcasters]]\nkind='arc'\nurl='https://arc")
		body.WriteString(string(rune('a' + i)))
		body.WriteString(".example'\n")
	}
	return body.String()
}
