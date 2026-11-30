package main

import (
	"bytes"
	"testing"
)

func TestDoctorContentChecks_APINotAvailableSkips(t *testing.T) {
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(map[string]interface{}{}, false, false) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0", issues)
	}
	if !bytes.Contains([]byte(out), []byte("skipped")) {
		t.Errorf("expected a skipped line when the API is not answering, got:\n%s", out)
	}
}

// No "content" field at all is what a real /status response looks like
// under the default serve = "all" (ServeStatus returns nil in that case,
// so handlers_status.go never adds the key) — this must read as "all", not
// as a missing/broken field.
func TestDoctorContentChecks_NoContentFieldReportsAllDefault(t *testing.T) {
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(map[string]interface{}{}, true, false) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0", issues)
	}
	if !bytes.Contains([]byte(out), []byte("all (default)")) {
		t.Errorf(`expected "all (default)", got:\n%s`, out)
	}
}

func TestDoctorContentChecks_OffReportsRefusedCount(t *testing.T) {
	statusResp := map[string]interface{}{
		"content": map[string]interface{}{
			"serve":   "off",
			"refused": float64(5),
		},
	}
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(statusResp, true, true) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0", issues)
	}
	for _, want := range []string{"content serving: off", "5 request(s) refused"} {
		if !bytes.Contains([]byte(out), []byte(want)) {
			t.Errorf("expected output to contain %q, got:\n%s", want, out)
		}
	}
}

func TestDoctorContentChecks_ScopedHealthyReportsIndexProgressNoWarnings(t *testing.T) {
	statusResp := map[string]interface{}{
		"content": map[string]interface{}{
			"serve":              "scoped",
			"index":              "ready",
			"origins":            float64(3),
			"origins_scanned":    float64(3),
			"origins_incomplete": float64(0),
			"origins_refused":    float64(0),
			"outpoints":          float64(10),
			"outpoints_cap":      float64(1000),
			"refused":            float64(2),
		},
	}
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(statusResp, true, true) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0", issues)
	}
	for _, want := range []string{"content serving: scoped, index ready", "3/3 origin(s) scanned", "10 outpoint(s) (cap 1000)", "2 request(s) refused"} {
		if !bytes.Contains([]byte(out), []byte(want)) {
			t.Errorf("expected output to contain %q, got:\n%s", want, out)
		}
	}
	if bytes.Contains([]byte(out), []byte("⚠")) {
		t.Errorf("expected no warnings for a fully scanned, nothing-refused index, got:\n%s", out)
	}
}

func TestDoctorContentChecks_ScopedWithoutOriginsOrFolderWarns(t *testing.T) {
	statusResp := map[string]interface{}{
		"content": map[string]interface{}{
			"serve": "scoped",
			"index": "ready",
		},
	}
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(statusResp, true, false) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0", issues)
	}
	if !bytes.Contains([]byte(out), []byte("scoped with nothing in scope: /content serves nothing")) {
		t.Errorf("expected empty-scope advisory, got:\n%s", out)
	}
}

func TestDoctorContentChecks_ScopedIncompleteScanWarnsButIsNotAnIssue(t *testing.T) {
	statusResp := map[string]interface{}{
		"content": map[string]interface{}{
			"serve":              "scoped",
			"index":              "warming",
			"origins":            float64(3),
			"origins_scanned":    float64(1),
			"origins_incomplete": float64(2),
		},
	}
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(statusResp, true, true) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0 — an incomplete scan retries on its own", issues)
	}
	if !bytes.Contains([]byte(out), []byte("2 origin(s) could not be fully scanned")) {
		t.Errorf("expected an incomplete-scan warning, got:\n%s", out)
	}
}

func TestDoctorContentChecks_ScopedCapRefusedOriginWarnsButIsNotAnIssue(t *testing.T) {
	statusResp := map[string]interface{}{
		"content": map[string]interface{}{
			"serve":           "scoped",
			"index":           "ready",
			"origins_refused": float64(1),
		},
	}
	var issues int
	out := captureStdout(t, func() { issues = doctorContentChecks(statusResp, true, true) })
	if issues != 0 {
		t.Errorf("issues = %d, want 0 — a cap-refused origin is retried once one is dropped or a cap is raised", issues)
	}
	if !bytes.Contains([]byte(out), []byte("1 origin(s) refused at a cap")) {
		t.Errorf("expected a cap-refused warning, got:\n%s", out)
	}
}
