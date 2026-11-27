package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
)

const (
	statusMismatch = `{"headers":{"height":976500,"checkpoint":{"height":976000,"hash":"00000000000000000410f3a9b647da18f6421063b9a9a0c34889037d7fddee8f","ok":false,"state":"mismatch","stored_hash":"` +
		`abababababababababababababababababababababababababababababababab"},"rules":{"mode":"enforce","violations":0}}}`
	statusUnreadable = `{"headers":{"height":976500,"checkpoint":{"height":976000,"hash":"h","ok":null,"state":"unreadable","error":"storage read error (see the node log)"},"rules":{"mode":"enforce","violations":0}}}`
	statusDamaged    = `{"headers":{"height":976500,"checkpoint":{"height":976000,"hash":"h","ok":true,"state":"match"},"rules":{"mode":"enforce","violations":0,"damage":{"height":976450,"kind":"unlinked","error":"stored header is not the block the header above it links to"}}}}`
	statusClean      = `{"headers":{"height":976500,"checkpoint":{"height":976000,"hash":"h","ok":true,"state":"match"},"rules":{"mode":"enforce","violations":0}}}`
	statusFresh      = `{"headers":{"height":0,"checkpoint":{"height":976000,"hash":"h","ok":null,"state":"not_reached"},"rules":{"mode":"enforce","violations":0}}}`
	statusSyncing    = `{"headers":{"height":5000,"checkpoint":{"height":976000,"hash":"h","ok":null,"state":"not_reached"},"rules":{"mode":"enforce","violations":0}}}`
	statusOldNode    = `{"headers":{"height":976500,"work":"1"}}`
)

// serveStatus answers /status with bodies[i] on the i-th request, repeating
// the last one.
func serveStatus(t *testing.T, bodies ...string) *httptest.Server {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		i := int(n.Add(1)) - 1
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bodies[i]))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHeaderRulesLine(t *testing.T) {
	if ok, line := headerRulesLine(config.BSVConfig{HeaderRulesEnforce: true}); !ok || !strings.Contains(line, "enforced") {
		t.Fatalf("enforced: ok=%v line=%q", ok, line)
	}
	ok, line := headerRulesLine(config.BSVConfig{HeaderRulesEnforce: false})
	if ok || !strings.Contains(line, "observe mode") || !strings.Contains(line, "header_rules_enforce = false") {
		t.Fatalf("observe: ok=%v line=%q", ok, line)
	}
}

type ruleModeRecorder struct{ calls []bool }

func (r *ruleModeRecorder) SetRulesEnforced(enforce bool) { r.calls = append(r.calls, enforce) }

// TestApplyHeaderRules: the store gets the configured mode, and only observe
// mode logs a startup warning, once.
func TestApplyHeaderRules(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	for _, enforce := range []bool{true, false} {
		buf.Reset()
		rec := &ruleModeRecorder{}
		applyHeaderRules(rec, config.BSVConfig{HeaderRulesEnforce: enforce})
		if len(rec.calls) != 1 || rec.calls[0] != enforce {
			t.Fatalf("enforce=%v: SetRulesEnforced calls %v", enforce, rec.calls)
		}
		want := 0
		if !enforce {
			want = 1
		}
		if got := strings.Count(buf.String(), "WARNING: header rules in observe mode"); got != want {
			t.Fatalf("enforce=%v: %d startup warnings, want %d:\n%s", enforce, got, want, buf.String())
		}
	}

	store, err := headers.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	applyHeaderRules(store, config.BSVConfig{HeaderRulesEnforce: false})
	if got := store.RulesStatus().Mode; got != "observe" {
		t.Fatalf("store mode %q after header_rules_enforce = false, want observe", got)
	}
}

// TestHeaderIntegrityProblem: a checkpoint mismatch, an unreadable checkpoint
// block and damage are findings; a clean store, a fresh one and an older
// node that does not report the fields are not.
func TestHeaderIntegrityProblem(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{statusMismatch, "disagrees with the checkpoint: it holds block abab"},
		{statusUnreadable, "cannot read its block at the checkpoint height 976000 (storage read error (see the node log))"},
		{statusDamaged, "damaged at height 976450 (unlinked: stored header is not the block the header above it links to)"},
		{statusClean, ""},
		{statusFresh, ""},
		{statusOldNode, ""},
	} {
		st, have := fetchHeaderIntegrity(serveStatus(t, tc.body).URL)
		if !have {
			t.Fatalf("%s: no status", tc.body)
		}
		got := st.problem()
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: problem %q, want %q", tc.body, got, tc.want)
		}
	}
}

// TestCheckHeaderIntegrityDiagnoseOnly: without --fix a finding is reported
// as one unresolved issue and nothing is wiped; a clean store reports
// nothing.
func TestCheckHeaderIntegrityDiagnoseOnly(t *testing.T) {
	dataDir := t.TempDir()
	marker := filepath.Join(dataDir, "headers", "CURRENT")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var n int
	out := captureStdout(t, func() { n = checkHeaderIntegrity(dataDir, serveStatus(t, statusMismatch).URL, nil, false, false) })
	if n != 1 || !strings.Contains(out, "✗ header store disagrees with the checkpoint") {
		t.Fatalf("unresolved %d, output:\n%s", n, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("diagnose-only mode touched the header store: %v", err)
	}
	out = captureStdout(t, func() { n = checkHeaderIntegrity(dataDir, serveStatus(t, statusClean).URL, nil, false, false) })
	if n != 0 || out != "" {
		t.Fatalf("a clean store: unresolved %d, output %q", n, out)
	}
}

// TestRebuildHeaderStoreWithoutActiveServices: the shared rebuild steps wipe
// the store and, with no active service to restart, report that and stop,
// as the prev-hash rebuild always has; the integrity rebuild then has
// nothing to verify.
func TestRebuildHeaderStoreWithoutActiveServices(t *testing.T) {
	dataDir := t.TempDir()
	marker := filepath.Join(dataDir, "headers", "CURRENT")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = applyHeaderIntegrityRebuild(dataDir, "http://127.0.0.1:1", nil) })
	if err != nil || !strings.Contains(out, "wiped") || !strings.Contains(out, "no active anvil services to restart") {
		t.Fatalf("err %v, output:\n%s", err, out)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("header store not wiped: %v", statErr)
	}
}

// TestWaitHeaderIntegrityCleared: the rebuild is verified once /status
// reports no finding and a height above 0, and not while the finding stays
// or sync has not started.
func TestWaitHeaderIntegrityCleared(t *testing.T) {
	wait, every := 2*time.Second, 5*time.Millisecond
	var err error
	out := captureStdout(t, func() {
		err = waitHeaderIntegrityCleared(serveStatus(t, statusMismatch, statusFresh, statusSyncing).URL, wait, every)
	})
	if err != nil || !strings.Contains(out, "reports clean and is syncing (height 5000)") {
		t.Fatalf("err %v, output:\n%s", err, out)
	}
	for _, tc := range []struct{ body, want string }{
		{statusMismatch, "disagrees with the checkpoint"},
		{statusFresh, "header sync has not started"},
	} {
		err := waitHeaderIntegrityCleared(serveStatus(t, tc.body).URL, 50*time.Millisecond, every)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err %v, want it to name %q", tc.body, err, tc.want)
		}
	}
}

// TestDoctorReportsHeaderIntegrity runs anvil doctor in diagnose-only mode
// against a local API whose /status reports a checkpoint mismatch, with the
// header rules off in the config: the Config section reports observe mode,
// the node's warning is printed, and the header-integrity finding is raised
// beside the prev-hash-mismatch check.
func TestDoctorReportsHeaderIntegrity(t *testing.T) {
	if os.Getenv("ANVIL_DOCTOR_HEADER_INTEGRITY_HELPER") == "1" {
		cmdDoctor([]string{"--no-fix", "--config", os.Getenv("ANVIL_DOCTOR_HEADER_INTEGRITY_CONFIG")})
		return
	}
	body := strings.Replace(statusMismatch, `{"headers":`,
		`{"warnings":["header store disagrees with the checkpoint: run anvil doctor"],"headers":`, 1)
	srv := serveStatus(t, body)
	dataDir := t.TempDir()
	for _, name := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(t.TempDir(), "anvil.toml")
	cfg := "[node]\n" +
		"data_dir = \"" + dataDir + "\"\n" +
		"api_listen = \"" + strings.TrimPrefix(srv.URL, "http://") + "\"\n" +
		"[bsv]\n" +
		"nodes = []\n" +
		"header_rules_enforce = false\n" +
		"[arc]\n" +
		"enabled = false\n"
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDoctorReportsHeaderIntegrity$")
	cmd.Env = append(os.Environ(),
		"ANVIL_DOCTOR_HEADER_INTEGRITY_HELPER=1",
		"ANVIL_DOCTOR_HEADER_INTEGRITY_CONFIG="+configPath,
	)
	out, _ := cmd.CombinedOutput()
	text := string(out)
	for _, want := range []string{
		"⚠ header rules in observe mode ([bsv] header_rules_enforce = false)",
		"⚠ node warning: header store disagrees with the checkpoint",
		"✗ header store disagrees with the checkpoint: it holds block abab",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
}
