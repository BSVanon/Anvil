package config

import (
	"log"
	"os"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// captureStdLog collects the standard logger's output until the test ends.
func captureStdLog(t *testing.T) *strings.Builder {
	t.Helper()
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

func TestLoadContentServeDefaultsToAll(t *testing.T) {
	logged := captureStdLog(t)
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.Serve != ContentServeAll || len(cfg.Content.AllowOrigins) != 0 {
		t.Fatalf("serve %q, allow_origins %q", cfg.Content.Serve, cfg.Content.AllowOrigins)
	}
	if strings.Contains(logged.String(), "allow_origins") {
		t.Fatalf("unexpected warning: %s", logged.String())
	}
}

// Each value loads as itself; allow_origins is normalized as track_origins
// is, and draws no warning in scoped mode.
func TestLoadContentServeValues(t *testing.T) {
	upper := strings.Repeat("AB", 32)
	for _, mode := range []string{ContentServeAll, ContentServeScoped, ContentServeOff} {
		logged := captureStdLog(t)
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
		warned := strings.Contains(logged.String(), "allow_origins is set but serve is")
		if warned != (mode != ContentServeScoped) {
			t.Fatalf("%s: warning %v, log %q", mode, warned, logged.String())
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
// through the standard logger — the same channel the allow_origins/serve
// mismatch above already warns on.
func TestLoadWarnsOnUnknownContentKey(t *testing.T) {
	logged := captureStdLog(t)
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserv = \"off\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.Serve != ContentServeAll {
		t.Fatalf("serve = %q, want the default to still apply", cfg.Content.Serve)
	}
	if !strings.Contains(logged.String(), "content: unknown [content] key(s)") || !strings.Contains(logged.String(), "content.serv") {
		t.Fatalf("expected a warning naming content.serv, got: %s", logged.String())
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
		logged := captureStdLog(t)
		if _, err := Load(writeTestConfig(t, t.TempDir(), body)); err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if strings.Contains(logged.String(), "unknown [content] key") {
			t.Fatalf("%q: unexpected warning: %s", body, logged.String())
		}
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
