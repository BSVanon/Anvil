package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

var rootObservationNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// rootObservationScope is a root scope owned by the test user, the way the
// system scope is owned by root.
func rootObservationScope(t *testing.T) (updatepolicy.RootScope, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	return updatepolicy.RootScope{Path: root, UID: os.Geteuid()}, filepath.Join(root, "run", "anvil_doctor")
}

func sampleRootRows() []Result {
	return []Result{
		{ID: "process.orphan", Status: StatusFail, Summary: "an orphan node process is running"},
		{ID: "systemd.service_active", Status: StatusOK, Fields: map[string]any{"unit": "anvil-a.service"}},
	}
}

func writeRootObservationFile(t *testing.T, scope updatepolicy.RootScope, path string, raw []byte) {
	t.Helper()
	if err := scope.WriteRootFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func encodedRootObservation(t *testing.T, generated time.Time, rows []Result, secrets ...string) []byte {
	t.Helper()
	raw, err := EncodeRootObservation(rows, secrets, generated)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRootObservationKeyIsTheConfigPathDigestPrefix(t *testing.T) {
	digest := sha256.Sum256([]byte("/etc/anvil/node-a.toml"))
	if got, want := RootObservationKey("/etc/anvil/node-a.toml"), hex.EncodeToString(digest[:])[:16]; got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}
	if got := RootObservationPath("/run/anvil_doctor", "/etc/anvil/node-a.toml"); got != "/run/anvil_doctor/"+RootObservationKey("/etc/anvil/node-a.toml")+".json" {
		t.Fatalf("path = %q", got)
	}
}

func TestEncodeRootObservationKeepsOnlyRootRowsAndRedactsSecrets(t *testing.T) {
	const secret = "Kz1SecretWifValueForTheRootFile"
	rows := append(sampleRootRows(),
		Result{ID: "systemd.crash_loop", Status: StatusOK, Fields: map[string]any{"unit": secret}},
		Result{ID: "automatic_update.remediation", Status: StatusOK},
		Result{ID: "api.reachable", Status: StatusOK},
		Result{ID: "config.file_secret", Status: StatusFail, Summary: "path /etc/anvil/node-a.toml is readable"},
		Result{ID: "data_dir.private", Status: StatusFail, Summary: "found " + secret},
	)
	raw := encodedRootObservation(t, rootObservationNow, rows, secret)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "/etc/anvil") {
		t.Fatalf("file leaked a secret or path: %s", raw)
	}
	var file struct {
		Version     int      `json:"version"`
		GeneratedAt int64    `json:"generated_at"`
		Results     []Result `json:"results"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Version != 1 || file.GeneratedAt != rootObservationNow.Unix() {
		t.Fatalf("header = %d %d", file.Version, file.GeneratedAt)
	}
	ids := make(map[string]Result)
	for _, result := range file.Results {
		ids[result.ID] = result
	}
	if _, ok := ids["automatic_update.remediation"]; ok {
		t.Fatal("remediation was written")
	}
	if _, ok := ids["api.reachable"]; ok {
		t.Fatal("a daemon row was written")
	}
	if got := ids["systemd.crash_loop"]; got.Code != CodeRedacted {
		t.Fatalf("secret row = %+v, want redacted", got)
	}
	if got := ids["config.file_secret"]; got.Summary != "check failed" || got.Status != StatusFail {
		t.Fatalf("summary = %q, want the fixed summary", got.Summary)
	}
	if got := ids["data_dir.private"]; got.Code != CodeRedacted {
		t.Fatalf("secret summary row = %+v, want redacted", got)
	}
}

func TestEncodeRootObservationRefusesAnOversizeFile(t *testing.T) {
	rows := make([]Result, 0, 2000)
	for index := 0; index < 2000; index++ {
		rows = append(rows, Result{ID: "systemd.crash_loop", Status: StatusOK, Fields: map[string]any{"unit": strings.Repeat("u", 100)}})
	}
	if _, err := EncodeRootObservation(rows, nil, rootObservationNow); err == nil {
		t.Fatal("an oversize observation was encoded")
	}
}

func TestReadRootObservationFreshStaleAndAbsent(t *testing.T) {
	scope, dir := rootObservationScope(t)
	path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
	if observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil); observed != nil || rows != nil {
		t.Fatalf("no file: observed=%v rows=%v", observed, rows)
	}
	writeRootObservationFile(t, scope, path, encodedRootObservation(t, rootObservationNow.Add(-10*time.Minute), sampleRootRows()))
	observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil)
	if len(observed) != 2 || len(rows) != 1 || rows[0].Status != StatusOK || rows[0].Fields["age_seconds"] != int64(600) {
		t.Fatalf("fresh: observed=%v rows=%+v", observed, rows)
	}
	for name, generated := range map[string]time.Time{
		"older than 45 minutes":       rootObservationNow.Add(-46 * time.Minute),
		"more than 2 minutes ahead":   rootObservationNow.Add(3 * time.Minute),
		"far in the past (epoch + 1)": time.Unix(1, 0),
	} {
		writeRootObservationFile(t, scope, path, encodedRootObservation(t, generated, sampleRootRows()))
		observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil)
		if observed != nil || len(rows) != 1 || rows[0].Status != StatusWarn || rows[0].Fields["reason"] != RootObservationStaleReason {
			t.Fatalf("%s: observed=%v rows=%+v", name, observed, rows)
		}
	}
	writeRootObservationFile(t, scope, path, encodedRootObservation(t, rootObservationNow.Add(90*time.Second), sampleRootRows()))
	if observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil); len(observed) != 2 || rows[0].Fields["age_seconds"] != int64(0) {
		t.Fatalf("within the skew: observed=%v rows=%+v", observed, rows)
	}
}

func assertRootObservationUntrusted(t *testing.T, name string, scope updatepolicy.RootScope, path string) {
	t.Helper()
	observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil)
	if observed != nil || len(rows) != 1 || rows[0].Status != StatusWarn || rows[0].Fields["reason"] != RootObservationUntrustedReason {
		t.Fatalf("%s: observed=%v rows=%+v, want untrusted", name, observed, rows)
	}
}

func TestReadRootObservationRefusesUntrustedFiles(t *testing.T) {
	fresh := func(t *testing.T) []byte { return encodedRootObservation(t, rootObservationNow, sampleRootRows()) }
	cases := map[string]func(t *testing.T, scope updatepolicy.RootScope, path string){
		"group-writable file": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			writeRootObservationFile(t, scope, path, fresh(t))
			if err := os.Chmod(path, 0o664); err != nil {
				t.Fatal(err)
			}
		},
		"other-writable directory": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			writeRootObservationFile(t, scope, path, fresh(t))
			if err := os.Chmod(filepath.Dir(path), 0o757); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked file": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			target := filepath.Join(filepath.Dir(path), "elsewhere.json")
			writeRootObservationFile(t, scope, target, fresh(t))
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked directory": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			real := filepath.Join(scope.Path, "real")
			writeRootObservationFile(t, scope, filepath.Join(real, filepath.Base(path)), fresh(t))
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
		},
		"oversize file": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			writeRootObservationFile(t, scope, path, append(fresh(t), []byte(strings.Repeat(" ", RootObservationMaxBytes))...))
		},
		"not JSON": func(t *testing.T, scope updatepolicy.RootScope, path string) {
			writeRootObservationFile(t, scope, path, []byte("{"))
		},
		"version 2":       rawRootObservation(`{"version":2,"generated_at":%d,"results":[]}`),
		"unknown field":   rawRootObservation(`{"version":1,"generated_at":%d,"results":[],"extra":true}`),
		"missing results": rawRootObservation(`{"version":1,"generated_at":%d}`),
		"trailing data":   rawRootObservation(`{"version":1,"generated_at":%d,"results":[]} {}`),
		"a daemon row":    rawRootObservation(`{"version":1,"generated_at":%d,"results":[{"id":"api.reachable","status":"ok"}]}`),
		"remediation":     rawRootObservation(`{"version":1,"generated_at":%d,"results":[{"id":"automatic_update.remediation","status":"ok"}]}`),
		"unknown row":     rawRootObservation(`{"version":1,"generated_at":%d,"results":[{"id":"made.up","status":"ok"}]}`),
		"a directory":     func(t *testing.T, scope updatepolicy.RootScope, path string) { mkdirAll(t, path) },
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			scope, dir := rootObservationScope(t)
			mkdirAll(t, dir)
			path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
			prepare(t, scope, path)
			assertRootObservationUntrusted(t, name, scope, path)
		})
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func rawRootObservation(format string) func(*testing.T, updatepolicy.RootScope, string) {
	return func(t *testing.T, scope updatepolicy.RootScope, path string) {
		writeRootObservationFile(t, scope, path, []byte(strings.Replace(format, "%d", jsonInt(rootObservationNow.Unix()), 1)))
	}
}

func jsonInt(value int64) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

// The daemon reads with uid 0 as the owner it trusts. A file and directory
// the daemon's own user wrote fail that check, so the daemon cannot forge
// root rows.
func TestReadRootObservationRefusesAFileTheDaemonUserWrote(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the daemon-user case needs a non-root test user")
	}
	scope, dir := rootObservationScope(t)
	path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
	writeRootObservationFile(t, scope, path, encodedRootObservation(t, rootObservationNow, sampleRootRows()))
	rootOwned := updatepolicy.RootScope{Path: scope.Path, UID: 0}
	assertRootObservationUntrusted(t, "daemon-user owned", rootOwned, path)
}

func TestReadRootObservationNeverReadsAnotherNodesFile(t *testing.T) {
	scope, dir := rootObservationScope(t)
	other := RootObservationPath(dir, "/etc/anvil/node-b.toml")
	writeRootObservationFile(t, scope, other, encodedRootObservation(t, rootObservationNow, sampleRootRows()))
	own := RootObservationPath(dir, "/etc/anvil/node-a.toml")
	if own == other {
		t.Fatal("two config paths share a key")
	}
	if observed, rows := ReadRootObservation(scope, own, rootObservationNow, nil); observed != nil || rows != nil {
		t.Fatalf("own file absent: observed=%v rows=%v", observed, rows)
	}
}

func TestReadRootObservationRedactsSecretsOnRead(t *testing.T) {
	const secret = "operator-token-0123456789abcdef"
	scope, dir := rootObservationScope(t)
	path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
	rows := []Result{{ID: "systemd.crash_loop", Status: StatusOK, Fields: map[string]any{"unit": secret}}}
	// Written without the secret known, as a file from another writer would be.
	writeRootObservationFile(t, scope, path, encodedRootObservation(t, rootObservationNow, rows))
	observed, _ := ReadRootObservation(scope, path, rootObservationNow, []string{secret})
	if len(observed) != 1 || observed[0].Code != CodeRedacted || observed[0].Fields != nil {
		t.Fatalf("observed = %+v, want the redacted replacement", observed)
	}
	report := Collect(context.Background(), Inputs{Configured: true, RootObservation: rows, KnownSecrets: []string{secret}})
	wire, _ := json.Marshal(report)
	if strings.Contains(string(wire), secret) {
		t.Fatalf("report leaked the secret: %s", wire)
	}
}

// A fresh observation replaces root-only; the freshness row is absent until a
// row is supplied.
func TestCollectUsesRootObservationRows(t *testing.T) {
	scope, dir := rootObservationScope(t)
	path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
	writeRootObservationFile(t, scope, path, encodedRootObservation(t, rootObservationNow, sampleRootRows()))
	observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil)
	report := Collect(context.Background(), Inputs{Configured: true, RootObservation: observed, LocalResults: rows})
	assertResult(t, report.Results, "process.orphan", "", StatusFail)
	assertResult(t, report.Results, "systemd.service_active", "", StatusOK)
	assertResult(t, report.Results, "systemd.crash_loop", "", StatusRootOnly)
	assertResult(t, report.Results, "automatic_update.remediation", "", StatusRootOnly)
	assertResult(t, report.Results, RootObservationID, "", StatusOK)
	without := Collect(context.Background(), Inputs{Configured: true})
	for _, result := range without.Results {
		if result.ID == RootObservationID {
			t.Fatal("the freshness row appears without a file")
		}
	}
}

func TestRootObservedIDsAreTheRootRowsLessRemediation(t *testing.T) {
	var want []string
	for _, def := range Manifest() {
		if def.RootOnly && def.ID != "automatic_update.remediation" {
			want = append(want, def.ID)
		}
	}
	if got := RootObservedIDs(); strings.Join(got, ",") != strings.Join(want, ",") || len(got) != 12 {
		t.Fatalf("root observed ids = %v, want %v", got, want)
	}
}
