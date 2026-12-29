package headers

import (
	"strings"
	"testing"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

const logRuleKept = "header broke a header rule and was kept"

// publicRuleText is the fixed /status text of a violation of each rule.
var publicRuleText = map[string]string{
	ruleTargetRange: "target out of range",
	ruleCheckpoint:  "checkpoint mismatch",
	ruleFloor:       "work below the difficulty floor",
}

// wantViolation fails unless the store has counted n violations, the last
// one by rule at height h, reported in the rule's fixed text.
func wantViolation(t *testing.T, s *Store, n uint64, rule string, h uint32) {
	t.Helper()
	st := s.RulesStatus()
	v := st.LastViolation
	if st.Mode != "observe" || st.Violations != n || v == nil || v.Rule != rule || v.Height != h || v.Hash == "" ||
		v.Error != publicRuleText[rule] || v.At == "" {
		t.Fatalf("rules status %+v (last %+v), want %d violations, the last by %s at %d (%q)", st, v, n, rule, h, publicRuleText[rule])
	}
}

// TestRulesModeReported: a store enforces the header rules until it is told
// not to, and reports which mode it is in.
func TestRulesModeReported(t *testing.T) {
	s := tmpStore(t)
	if got := s.RulesStatus().Mode; got != "enforce" {
		t.Fatalf("a new store's mode is %q, want enforce", got)
	}
	for _, step := range []struct {
		enforce bool
		want    string
	}{{false, "observe"}, {true, "enforce"}} {
		s.SetRulesEnforced(step.enforce)
		if got := s.RulesStatus().Mode; got != step.want {
			t.Fatalf("SetRulesEnforced(%v): mode %q, want %q", step.enforce, got, step.want)
		}
	}
}

// TestObserveModeKeepsFloorViolation: in observe mode the forged header the
// floor rejects is stored, counted as a difficulty_floor violation, and
// logged at WARN.
func TestObserveModeKeepsFloorViolation(t *testing.T) {
	c := loadRealChain(t)
	logs := captureLog(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	s.SetRulesEnforced(false)
	if err := s.AddHeaders(976501, []*wire.BlockHeader{forgedHeader(t)}); err != nil {
		t.Fatalf("observe mode must keep the forged header: %v", err)
	}
	if s.Tip() != 976501 {
		t.Fatalf("tip %d, want 976501", s.Tip())
	}
	wantViolation(t, s, 1, ruleFloor, 976501)
	if v := s.RulesStatus().LastViolation; v.Hash != forgedHash976501 || !strings.Contains(v.Error, ErrDifficultyFloor.Error()) {
		t.Fatalf("violation %+v, want the forged header's floor error", v)
	}
	// The warning names the failing rule without disclosing the block hash.
	if out := logs.String(); strings.Count(out, logRuleKept) != 1 || !strings.Contains(out, "rule="+ruleFloor) ||
		strings.Contains(out, "hash=") || strings.Contains(out, "error=") {
		t.Fatalf("want one WARN line for the kept header:\n%s", out)
	}
}

// TestObserveModeCountsHeadersNotRules: a header that breaks two rules is one
// violation. Above the checkpoint, a positive target past the proof-of-work
// limit (bits 0xff123456) is kept as v3.6.2 kept it, and its zero work also
// breaks the difficulty floor: /status counts one header and names both
// rules, and the log line names both for that one header.
func TestObserveModeCountsHeadersNotRules(t *testing.T) {
	c := loadRealChain(t)
	logs := captureLog(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	s.SetRulesEnforced(false)
	hdr := *c.at(976501)
	hdr.Bits = 0xff123456
	if err := s.AddHeaders(976501, []*wire.BlockHeader{&hdr}); err != nil {
		t.Fatalf("observe mode must keep the header: %v", err)
	}
	st := s.RulesStatus()
	v := st.LastViolation
	wantRule := ruleTargetRange + "," + ruleFloor
	wantErr := publicRuleText[ruleTargetRange] + "; " + publicRuleText[ruleFloor]
	if st.Violations != 1 || v == nil || v.Height != 976501 || v.Hash != hdr.BlockHash().String() ||
		v.Rule != wantRule || v.Error != wantErr {
		t.Fatalf("rules status %+v (last %+v), want 1 violation at 976501 by %q (%q)", st, v, wantRule, wantErr)
	}
	if out := logs.String(); strings.Count(out, logRuleKept) != 1 || !strings.Contains(out, "rule="+wantRule) ||
		!strings.Contains(out, "in_batch=1") {
		t.Fatalf("want one WARN line naming both rules of one header:\n%s", out)
	}
}

// TestObserveModeTargetRange: in observe mode a target past the
// proof-of-work limit is kept and counted, as v3.6.2 kept it, but the store
// still rejects what v3.6.2 rejected: a target of zero or below, and a hash
// above its target. Each header replaces block 975500, below the checkpoint,
// where no other rule applies.
func TestObserveModeTargetRange(t *testing.T) {
	c := loadRealChain(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 975499))
	s.SetRulesEnforced(false)
	for _, tc := range []struct {
		bits uint32
		why  string
	}{
		{0x1d010000, "exceeds target"}, // past the limit, and its hash is above it
		{0x1d80ffff, "zero or below"},  // negative
		{0x00000000, "zero or below"},
		{0x01003456, "zero or below"},
	} {
		hdr := *c.at(975500)
		hdr.Bits = tc.bits
		if err := s.AddHeaders(975500, []*wire.BlockHeader{&hdr}); err == nil || !strings.Contains(err.Error(), tc.why) {
			t.Fatalf("bits 0x%08x: err = %v, want the rejection v3.6.2 made (%s)", tc.bits, err, tc.why)
		}
	}
	hdr := *c.at(975500)
	hdr.Nonce++
	if err := s.AddHeaders(975500, []*wire.BlockHeader{&hdr}); err == nil || !strings.Contains(err.Error(), "exceeds target") {
		t.Fatalf("a hash above its target: err = %v, want a rejection", err)
	}
	if st := s.RulesStatus(); st.Violations != 0 {
		t.Fatalf("rejected headers were counted: %+v", st)
	}
	for i, bits := range []uint32{0x2100ffff, 0xff123456} {
		hdr := *c.at(975500 + uint32(i))
		hdr.Bits = bits
		if i > 0 {
			hdr.PrevBlock = tipHashOf(t, s)
		}
		if err := s.AddHeaders(975500+uint32(i), []*wire.BlockHeader{&hdr}); err != nil {
			t.Fatalf("bits 0x%08x: %v, want it kept as v3.6.2 kept it", bits, err)
		}
		wantViolation(t, s, uint64(i+1), ruleTargetRange, 975500+uint32(i))
		if v := s.RulesStatus().LastViolation; !strings.Contains(v.Error, ErrTargetOutOfRange.Error()) {
			t.Fatalf("violation %+v, want the range error", v)
		}
	}
}

func tipHashOf(t *testing.T, s *Store) chainhash.Hash {
	t.Helper()
	h, err := s.hashAtHeight(s.Tip())
	if err != nil {
		t.Fatal(err)
	}
	return *h
}

// TestObserveModeCheckpoint: in observe mode a block at the checkpoint height
// that is not the checkpoint block is stored and counted, and so is a heavier
// fork that ends below the checkpoint and drops the checkpoint block. Fork
// branches without real proof of work use a store that skips only the hash
// comparison.
func TestObserveModeCheckpoint(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)

	t.Run("another block at the checkpoint height", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, cp-1))
		s.SetRulesEnforced(false)
		other := relinked(c.at(cp-1).BlockHash(), c.span(cp, cp), 0x01)
		if err := s.AddHeaders(cp, other); err != nil {
			t.Fatalf("observe mode must keep it: %v", err)
		}
		wantViolation(t, s, 1, ruleCheckpoint, cp)
		if v := s.RulesStatus().LastViolation; v.Hash != other[0].BlockHash().String() {
			t.Fatalf("violation %+v, want the stored block's hash", v)
		}
		if st := s.CheckpointStatus(); st.State != CheckpointMismatch {
			t.Fatalf("checkpoint status %+v, want the mismatch reported", st)
		}
	})

	t.Run("a heavier fork that ends below the checkpoint", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, 976050))
		s.SetRulesEnforced(false)
		fork := withBits(c.at(975950).BlockHash(), 40, 0x03000001, c.at(975951))
		adopted, _, err := s.ReorgTo(fork)
		if err != nil || !adopted {
			t.Fatalf("adopted=%v err=%v, want the fork adopted in observe mode", adopted, err)
		}
		if s.Tip() != 975990 {
			t.Fatalf("tip %d, want 975990", s.Tip())
		}
		wantViolation(t, s, 1, ruleCheckpoint, cp)
		if v := s.RulesStatus().LastViolation; !strings.Contains(v.Error, ErrCheckpointMismatch.Error()) {
			t.Fatalf("violation %+v, want the checkpoint error", v)
		}
	})
}

// TestObserveModeCountsOnlyStoredHeaders: a violation is counted only when
// its batch is stored; a batch that fails later, and a lighter fork that is
// not adopted, count nothing and log nothing.
func TestObserveModeCountsOnlyStoredHeaders(t *testing.T) {
	c := loadRealChain(t)
	logs := captureLog(t)

	failed := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	failed.SetRulesEnforced(false)
	unlinked := *c.at(976503)
	err := failed.AddHeaders(976501, []*wire.BlockHeader{forgedHeader(t), &unlinked})
	if err == nil || !strings.Contains(err.Error(), "linkage mismatch") {
		t.Fatalf("err = %v, want the batch refused at its second header", err)
	}
	assertTipUnchanged(t, failed, c, 976500)

	lighter := openSeededStore(t, productionStore, c.first, c.span(c.first, 976510))
	lighter.SetRulesEnforced(false)
	adopted, _, err := lighter.ReorgTo([]*wire.BlockHeader{forgedHeader(t)})
	if err != nil || adopted {
		t.Fatalf("adopted=%v err=%v, want the lighter fork kept out without an error", adopted, err)
	}
	assertTipUnchanged(t, lighter, c, 976510)

	for name, s := range map[string]*Store{"failed batch": failed, "lighter fork": lighter} {
		if st := s.RulesStatus(); st.Violations != 0 || st.LastViolation != nil {
			t.Fatalf("%s: rules status %+v, want nothing counted", name, st)
		}
	}
	if strings.Contains(logs.String(), logRuleKept) {
		t.Fatalf("a header that was not stored was logged as kept:\n%s", logs)
	}
}
