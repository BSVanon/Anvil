package updatepolicy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validUnitRecord() UnitRecord {
	return UnitRecord{
		Version: UnitRecordVersion, Service: "anvil-a", Outcome: UnitRecognized, CheckedAt: 1796040000,
		Files:      []UnitFileFingerprint{{Path: "/etc/systemd/system/anvil-a.service", Device: 1, Inode: 2, Size: 3, MtimeNs: 4}},
		DropInDirs: []UnitDropInDir{{Path: "/etc/systemd/system/anvil-a.service.d", Entries: []string{"a.conf", "private-tmp.conf"}}},
	}
}

func TestUnitRecordParseAcceptsOnlyFixedTokensAndCleanPaths(t *testing.T) {
	raw, err := json.Marshal(validUnitRecord())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseUnitRecord(raw); err != nil {
		t.Fatalf("valid record: %v", err)
	}
	tests := map[string]func(*UnitRecord){
		"version":               func(r *UnitRecord) { r.Version = 2 },
		"service with space":    func(r *UnitRecord) { r.Service = "anvil a" },
		"negative time":         func(r *UnitRecord) { r.CheckedAt = -1 },
		"unknown outcome":       func(r *UnitRecord) { r.Outcome = "maybe" },
		"recognized with cause": func(r *UnitRecord) { r.Reason = "User" },
		"recognized no files":   func(r *UnitRecord) { r.Files = []UnitFileFingerprint{} },
		"free-text reason":      func(r *UnitRecord) { r.Outcome, r.Reason = UnitUnrecognized, "see <script>" },
		"long reason":           func(r *UnitRecord) { r.Outcome, r.Reason = UnitUnrecognized, strings.Repeat("a", 65) },
		"relative file":         func(r *UnitRecord) { r.Files[0].Path = "anvil-a.service" },
		"unclean file":          func(r *UnitRecord) { r.Files[0].Path = "/etc/systemd/../anvil-a.service" },
		"nil dirs":              func(r *UnitRecord) { r.DropInDirs = nil },
		"duplicate dir":         func(r *UnitRecord) { r.DropInDirs = append(r.DropInDirs, r.DropInDirs[0]) },
		"unsorted entries":      func(r *UnitRecord) { r.DropInDirs[0].Entries = []string{"b.conf", "a.conf"} },
		"entry with slash":      func(r *UnitRecord) { r.DropInDirs[0].Entries = []string{"x/a.conf"} },
		"entry not conf":        func(r *UnitRecord) { r.DropInDirs[0].Entries = []string{"a.txt"} },
		"nil entries":           func(r *UnitRecord) { r.DropInDirs[0].Entries = nil },
	}
	for name, mutate := range tests {
		record := validUnitRecord()
		mutate(&record)
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseUnitRecord(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	unrecognized := validUnitRecord()
	unrecognized.Outcome, unrecognized.Reason = UnitUnrecognized, "ReadWritePaths"
	if err := ValidateUnitRecord(unrecognized); err != nil {
		t.Fatalf("unrecognized record: %v", err)
	}
	if err := validateRootUnitRecord(unrecognized); err != nil {
		t.Fatalf("root unrecognized record: %v", err)
	}
	unknown := unrecognized
	unknown.Reason = "not_a_root_reason"
	if err := ValidateUnitRecord(unknown); err != nil {
		t.Fatalf("daemon-readable replacement: %v", err)
	}
	if err := validateRootUnitRecord(unknown); err == nil {
		t.Fatal("root accepted an unknown unit reason")
	}
	for name, body := range map[string]string{
		"unknown field": strings.Replace(string(raw), `"version"`, `"extra":1,"version"`, 1),
		"trailing data": string(raw) + "{}",
		"oversized":     strings.Repeat(" ", MaxUnitRecordSize+1),
	} {
		if _, err := ParseUnitRecord([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// T2: a negative updated_at is refused, so a valid policy always leaves
// room for one dated strictly older.
func TestDesiredRejectsNegativeUpdatedAt(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if _, err := ParseDesired([]byte(`{"enabled":true,"delay_seconds":1,"generation":1,"updated_at":-1}`), now); err == nil {
		t.Fatal("negative updated_at accepted")
	}
	if _, err := ParseDesired([]byte(`{"enabled":true,"delay_seconds":1,"generation":1,"updated_at":0}`), now); err != nil {
		t.Fatalf("zero updated_at: %v", err)
	}
}
