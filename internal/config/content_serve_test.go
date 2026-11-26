package config

import (
	"log"
	"os"
	"strings"
	"testing"
)

// captureLog collects the standard logger's output until the test ends.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

func TestLoadContentServeDefaultsToAll(t *testing.T) {
	logged := captureLog(t)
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
		logged := captureLog(t)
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
