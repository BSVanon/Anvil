package config

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestLoadContentServeDefaultsToAll(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.Serve != ContentServeAll || len(cfg.Content.AllowOrigins) != 0 {
		t.Fatalf("serve %q, allow_origins %q", cfg.Content.Serve, cfg.Content.AllowOrigins)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", cfg.Warnings)
	}
}

// Each value loads as itself; allow_origins is normalized as track_origins
// is, and draws no warning in scoped mode.
func TestLoadContentServeValues(t *testing.T) {
	upper := strings.Repeat("AB", 32)
	for _, mode := range []string{ContentServeAll, ContentServeScoped, ContentServeOff} {
		cfg, err := Load(writeTestConfig(t, t.TempDir(), `
[content]
serve = "`+mode+`"
allow_origins = ["`+upper+`.2", " `+strings.Repeat("0", 64)+`_01 "]
`))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		want := []string{strings.ToLower(upper) + "_2", strings.Repeat("0", 64) + "_1"}
		if c := cfg.Content; c.Serve != mode || len(c.AllowOrigins) != 2 || c.AllowOrigins[0] != want[0] || c.AllowOrigins[1] != want[1] {
			t.Fatalf("%s: serve %q, allow_origins %q", mode, c.Serve, c.AllowOrigins)
		}
		warned := strings.Contains(strings.Join(cfg.Warnings, "\n"), "allow_origins is set but serve is")
		if warned != (mode != ContentServeScoped) {
			t.Fatalf("%s: warning %v, warnings %q", mode, warned, cfg.Warnings)
		}
	}
}

func TestLoadContentServeRefusesUnknownValues(t *testing.T) {
	for _, bad := range []string{"everything", "ALL", "Scoped", " off", "none"} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserve = \""+bad+"\"\n"))
		if err == nil || !strings.Contains(err.Error(), "invalid [content] serve") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestLoadContentAllowOriginsRefusesNonOutpoints(t *testing.T) {
	for _, bad := range []string{"", "not-an-outpoint", strings.Repeat("0", 63) + "_0", strings.Repeat("0", 64) + "_4294967296", strings.Repeat("g", 64) + "_0"} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserve = \"scoped\"\nallow_origins = [\""+bad+"\"]\n"))
		if err == nil || !strings.Contains(err.Error(), "allow_origins") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

// A misspelled [content] key is otherwise silent: TOML accepts it (an
// unknown key is not a parse error), and no ContentConfig field claims it,
// so serve quietly keeps its default. Load must warn about this, by name,
// through Config.Warnings — the same channel the allow_origins/serve
// mismatch above already uses.
func TestLoadWarnsOnUnknownContentKey(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserv = \"off\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.Serve != ContentServeAll {
		t.Fatalf("serve = %q, want the default to still apply", cfg.Content.Serve)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "content: unknown [content] key(s)") || !strings.Contains(got, "at TOML entries [2]") || strings.Contains(got, "content.serv") {
		t.Fatalf("expected a warning naming content.serv, got: %s", got)
	}
}

func TestLoadRecordsWarningsWithoutPrinting(t *testing.T) {
	var printed bytes.Buffer
	original := log.Writer()
	log.SetOutput(&printed)
	t.Cleanup(func() { log.SetOutput(original) })
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserv = \"off\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "at TOML entries [2]") || strings.Contains(cfg.Warnings[0], "content.serv") {
		t.Fatalf("warnings = %v", cfg.Warnings)
	}
	if got := printed.String(); got != "" {
		t.Fatalf("Load printed warning: %q", got)
	}
}

// A correctly spelled [content] block, and a misspelled key under some
// other table entirely, must both stay silent — this warning is scoped to
// [content] only.
func TestLoadNoUnknownContentKeyWarningWhenNotApplicable(t *testing.T) {
	cases := []string{
		"[content]\nserve = \"scoped\"\nallow_origins = [\"" + strings.Repeat("0", 64) + "_0\"]\n",
		"[node]\nnam = \"test\"\n",
	}
	for _, body := range cases {
		cfg, err := Load(writeTestConfig(t, t.TempDir(), body))
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if strings.Contains(strings.Join(cfg.Warnings, "\n"), "unknown [content] key") {
			t.Fatalf("%q: unexpected warnings: %s", body, cfg.Warnings)
		}
	}
}

func TestLoadScopedContentAddsValidExplorerOrigin(t *testing.T) {
	origin := strings.Repeat("AB", 32) + ".2"
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[api]\nexplorer_origin = \""+origin+"\"\n[content]\nserve = \"scoped\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Content.AllowOrigins, []string{strings.ToLower(strings.Repeat("AB", 32)) + "_2"}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("allow_origins = %v, want %v", got, want)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", cfg.Warnings)
	}
}

func TestLoadScopedContentWarnsForInvalidExplorerOrigin(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[api]\nexplorer_origin = \"/private/explorer-origin\"\n[content]\nserve = \"scoped\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Content.AllowOrigins) != 0 {
		t.Fatalf("allow_origins = %v, want none", cfg.Content.AllowOrigins)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "api.explorer_origin is not a valid outpoint") || strings.Contains(got, "/private/explorer-origin") {
		t.Fatalf("warnings = %q, want invalid explorer_origin warning", got)
	}
}

func TestUndecodedContentKeys(t *testing.T) {
	var cfg Config
	md, err := toml.Decode("[content]\nserv = \"off\"\nallow_origins = [\"x\"]\n\n[node]\nnam = \"test\"\n", &cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := undecodedContentKeys(md)
	want := []string{"content.serv"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v (node.nam is a different table and must not appear)", got, want)
	}
}

func TestUnknownContentKeys(t *testing.T) {
	dir := t.TempDir()
	path := writeTestConfig(t, dir, "[content]\nserv = \"off\"\n")
	if got := UnknownContentKeys(path); len(got) != 1 || got[0] != "content.serv" {
		t.Fatalf("got %v, want [content.serv]", got)
	}

	cleanPath := writeTestConfig(t, dir, "[content]\nserve = \"off\"\n")
	if got := UnknownContentKeys(cleanPath); len(got) != 0 {
		t.Fatalf("got %v, want none for a correctly spelled key", got)
	}

	if got := UnknownContentKeys(dir + "/does-not-exist.conf"); got != nil {
		t.Fatalf("got %v, want nil for a path that fails to read — Load already reports that error", got)
	}
}
