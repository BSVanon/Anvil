package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
)

// integrityStore is a header store whose checkpoint and rules reports are
// fixed by the test.
type integrityStore struct {
	*headers.Store
	cp    headers.CheckpointStatus
	rules headers.RulesStatus
}

func (s integrityStore) CheckpointStatus() headers.CheckpointStatus { return s.cp }
func (s integrityStore) RulesStatus() headers.RulesStatus           { return s.rules }

// headersAndWarnings GETs path and returns its headers object and warnings.
func headersAndWarnings(t *testing.T, srv *Server, path string) (map[string]interface{}, []string) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status %d", path, w.Code)
	}
	var body struct {
		Headers  map[string]interface{} `json:"headers"`
		Warnings []string               `json:"warnings"`
	}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	if body.Headers == nil {
		t.Fatalf("%s: no headers object", path)
	}
	return body.Headers, body.Warnings
}

func warningWith(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// TestStatusShowsHeaderIntegrity: /status and /stats carry headers.checkpoint
// and headers.rules, added next to the existing header fields, and a fresh
// store raises no warning from them.
func TestStatusShowsHeaderIntegrity(t *testing.T) {
	srv := testServer(t)
	for _, path := range []string{"/status", "/stats"} {
		hdrs, warnings := headersAndWarnings(t, srv, path)
		cp, _ := hdrs["checkpoint"].(map[string]interface{})
		if cp["height"] != float64(976000) || cp["state"] != headers.CheckpointNotReached || len(cp["hash"].(string)) != 64 {
			t.Errorf("%s: checkpoint %v, want 976000 not_reached", path, cp)
		}
		if ok, present := cp["ok"]; !present || ok != nil {
			t.Errorf("%s: checkpoint.ok = %v (present %v), want null below the checkpoint height", path, ok, present)
		}
		rules, _ := hdrs["rules"].(map[string]interface{})
		if rules["mode"] != "enforce" || rules["violations"] != float64(0) {
			t.Errorf("%s: rules %v, want enforce with no violations", path, rules)
		}
		for _, key := range []string{"last_violation", "damage"} {
			if _, ok := rules[key]; ok {
				t.Errorf("%s: rules.%s present on a fresh store: %v", path, key, rules)
			}
		}
		for _, key := range []string{"height", "work", "hash", "difficulty_check"} {
			if _, ok := hdrs[key]; !ok {
				t.Errorf("%s: headers.%s missing beside the new fields", path, key)
			}
		}
		if warningWith(warnings, "header store") || warningWith(warnings, "header rule") {
			t.Errorf("%s: a fresh store warned: %v", path, warnings)
		}
	}
}

// TestStatusWarnsOnHeaderIntegrity: a checkpoint mismatch, an unreadable
// checkpoint block, damage, and headers kept in observe mode each show in
// the fields and add a warning; none of them names header bits or
// difficulty.
func TestStatusWarnsOnHeaderIntegrity(t *testing.T) {
	no, cpHash := false, "00000000000000000410f3a9b647da18f6421063b9a9a0c34889037d7fddee8f"
	for _, tc := range []struct {
		name  string
		cp    headers.CheckpointStatus
		rules headers.RulesStatus
		field func(hdrs map[string]interface{}) bool
		warn  string
	}{
		{
			name: "checkpoint mismatch",
			cp: headers.CheckpointStatus{Height: 976000, Hash: cpHash, OK: &no, State: headers.CheckpointMismatch,
				StoredHash: strings.Repeat("ab", 32)},
			rules: headers.RulesStatus{Mode: "enforce"},
			field: func(h map[string]interface{}) bool {
				cp := h["checkpoint"].(map[string]interface{})
				return cp["ok"] == false && cp["state"] == "mismatch" && cp["stored_hash"] == strings.Repeat("ab", 32)
			},
			warn: "disagrees with the checkpoint",
		},
		{
			name: "checkpoint block unreadable",
			cp: headers.CheckpointStatus{Height: 976000, Hash: cpHash, State: headers.CheckpointUnreadable,
				Error: "storage read error (see the node log)"},
			rules: headers.RulesStatus{Mode: "enforce"},
			field: func(h map[string]interface{}) bool {
				cp := h["checkpoint"].(map[string]interface{})
				ok, present := cp["ok"]
				return present && ok == nil && cp["state"] == "unreadable" && cp["error"] == "storage read error (see the node log)"
			},
			warn: "cannot read its block at the checkpoint height",
		},
		{
			name: "damage in the stored window",
			cp:   headers.CheckpointStatus{Height: 976000, Hash: cpHash, State: headers.CheckpointNotReached},
			rules: headers.RulesStatus{Mode: "enforce", Damage: &headers.StoreDamage{Height: 976450, Kind: "unlinked",
				Error: "stored header is not the block the header above it links to", At: "2026-11-27T00:00:00Z"}},
			field: func(h map[string]interface{}) bool {
				d, _ := h["rules"].(map[string]interface{})["damage"].(map[string]interface{})
				return d["height"] == float64(976450) && d["kind"] == "unlinked"
			},
			warn: "header store damaged at height 976450",
		},
		{
			name: "headers kept in observe mode",
			cp:   headers.CheckpointStatus{Height: 976000, Hash: cpHash, State: headers.CheckpointNotReached},
			rules: headers.RulesStatus{Mode: "observe", Violations: 3, LastViolation: &headers.RuleViolation{
				Height: 976501, Hash: strings.Repeat("cd", 32), Rule: "difficulty_floor", Error: "work below the difficulty floor", At: "2026-11-27T00:00:00Z"}},
			field: func(h map[string]interface{}) bool {
				r := h["rules"].(map[string]interface{})
				lv, _ := r["last_violation"].(map[string]interface{})
				return r["mode"] == "observe" && r["violations"] == float64(3) && lv["rule"] == "difficulty_floor"
			},
			warn: "3 header(s) broke a header rule and were kept",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			hs := srv.headerStore.(*headers.Store)
			srv.headerStore = integrityStore{Store: hs, cp: tc.cp, rules: tc.rules}
			for _, path := range []string{"/status", "/stats"} {
				hdrs, warnings := headersAndWarnings(t, srv, path)
				if !tc.field(hdrs) {
					t.Errorf("%s: headers %v do not report it", path, hdrs)
				}
				if !warningWith(warnings, tc.warn) {
					t.Errorf("%s: warnings %v, want one with %q", path, warnings, tc.warn)
				}
				for _, w := range warnings {
					if lw := strings.ToLower(w); strings.Contains(lw, "difficulty") || strings.Contains(lw, "bits") {
						t.Errorf("%s: warning %q names header bits or difficulty", path, w)
					}
				}
			}
		})
	}
}
