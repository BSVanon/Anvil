package api

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/headers"
)

// headerIntegrity adds what the header store reports about its own chain to
// the headers object of /status and /stats, and returns the warnings it
// raises:
//
//   - headers.checkpoint: whether the stored block at the checkpoint height
//     is the checkpoint block (ok true or false, or null when the tip is
//     below that height or the block cannot be read).
//   - headers.rules: the header rules' mode ("enforce", or "observe" when
//     [bsv] header_rules_enforce = false), the headers kept in observe mode
//     that broke a rule, and the latest damage found in the stored headers
//     the rules read.
//
// A checkpoint mismatch, an unreadable checkpoint block and damage each warn
// with the remedy, which anvil doctor offers: a header rebuild. Headers kept
// in observe mode warn too. None of these stops sync. The warnings never name
// header bits or difficulty: those words belong to the observe-only
// difficulty check, which never warns. The error texts they quote are the
// store's fixed text, never a raw storage error, so they show no file name or
// path.
func (s *Server) headerIntegrity(info map[string]interface{}) []string {
	var warnings []string
	if cs, ok := s.headerStore.(interface {
		CheckpointStatus() headers.CheckpointStatus
	}); ok {
		st := cs.CheckpointStatus()
		info["checkpoint"] = st
		switch st.State {
		case headers.CheckpointMismatch:
			warnings = append(warnings, fmt.Sprintf(
				"header store disagrees with the checkpoint: it holds block %s at height %d, the checkpoint is %s; run anvil doctor to rebuild the header store",
				st.StoredHash, st.Height, st.Hash))
		case headers.CheckpointUnreadable:
			warnings = append(warnings, fmt.Sprintf(
				"header store cannot read its block at the checkpoint height %d (%s); run anvil doctor to rebuild the header store",
				st.Height, st.Error))
		}
	}
	if rs, ok := s.headerStore.(interface{ RulesStatus() headers.RulesStatus }); ok {
		st := rs.RulesStatus()
		info["rules"] = st
		if d := st.Damage; d != nil {
			warnings = append(warnings, fmt.Sprintf(
				"header store damaged at height %d (%s: %s); run anvil doctor to rebuild the header store",
				d.Height, d.Kind, d.Error))
		}
		if st.Violations > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"%d header(s) broke a header rule and were kept (observe mode: [bsv] header_rules_enforce = false)",
				st.Violations))
		}
	}
	return warnings
}
