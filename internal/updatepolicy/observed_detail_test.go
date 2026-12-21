//go:build linux || darwin

package updatepolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObservedDetailKeepsLegacyFileReadable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: dir, UID: os.Geteuid()}
	path := filepath.Join(dir, "observed.json")
	detail := Observed{
		CheckedAt: 1796040000, PerService: map[string]string{}, Outcome: "waiting_delay",
		Result: "waiting", EligibleAt: "2026-12-01T12:00:00Z", Message: ObservedMessage("waiting"),
	}
	if err := scope.WriteObserved(path, detail); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Match the previous daemon's strict decoder and original field set.
	var legacy struct {
		CheckedAt           int64             `json:"checked_at"`
		Effective           Effective         `json:"effective"`
		PerService          map[string]string `json:"per_service"`
		Outcome             string            `json:"outcome"`
		RunningVersion      string            `json:"running_version"`
		LatestVersion       string            `json:"latest_version,omitempty"`
		DiscoveryIncomplete bool              `json:"discovery_incomplete,omitempty"`
		DiscoveryBound      string            `json:"discovery_bound,omitempty"`
	}
	oldDecoder := json.NewDecoder(bytes.NewReader(raw))
	oldDecoder.DisallowUnknownFields()
	if err := oldDecoder.Decode(&legacy); err != nil || legacy.Outcome != detail.Outcome {
		t.Fatalf("legacy observation = %+v, err=%v", legacy, err)
	}
	if got, reason, err := scope.ReadObserved(path); err != nil || reason != "" ||
		got.Result != detail.Result || got.EligibleAt != detail.EligibleAt || got.Message != detail.Message {
		t.Fatalf("observation = %+v, reason=%q, err=%v", got, reason, err)
	}

	// An older writer may replace the observation with identical JSON bytes.
	if err := scope.WriteRootFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	if got, reason, err := scope.ReadObserved(path); err != nil || reason != "" ||
		got.Outcome != detail.Outcome || got.Result != "" || got.EligibleAt != "" || got.Message != "" {
		t.Fatalf("observation after legacy rewrite = %+v, reason=%q, err=%v", got, reason, err)
	}
}

func TestParseObservedAcceptsOnlySafeDetail(t *testing.T) {
	for _, test := range []struct {
		extra string
		valid bool
	}{
		{extra: "", valid: true},
		{extra: `,"result":"waiting","eligible_at":"2026-12-01T12:00:00Z","message":"the release delay has not elapsed"`, valid: true},
		{extra: `,"result":"waiting_delay"`, valid: true},
		{extra: `,"result":"unexpected"`},
		{extra: `,"result":"waiting","eligible_at":"tomorrow"`},
		{extra: `,"result":"waiting","message":"error opening /root/private"`},
		{extra: `,"result":"waiting","message":"automatic update failed"`},
	} {
		_, err := ParseObserved([]byte(`{"outcome":"waiting_delay","per_service":{}` + test.extra + "}"))
		if (err == nil) != test.valid || err != nil && strings.Contains(err.Error(), "/root/private") {
			t.Errorf("details %q: err=%v, want valid=%t", test.extra, err, test.valid)
		}
	}
}
