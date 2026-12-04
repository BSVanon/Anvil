package api

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/libsv/go-p2p/wire"
)

// buildHeaderStatus is the headers object of /status and /stats. The public
// view carries numbers and the fixed vocabulary only: sync.last_source shows
// its kind (headers.SourceKind), where the operator view keeps the full value.
func (s *Server) buildHeaderStatus(operator bool) (map[string]interface{}, []string) {
	tip := s.headerStore.Tip()
	work := s.headerStore.Work()
	info := map[string]interface{}{
		"height": tip,
		"work":   work.String(),
	}
	var warnings []string

	if hash, err := s.headerStore.HashAtHeight(tip); err == nil && hash != nil {
		info["hash"] = hash.String()
	}
	if raw, err := s.headerStore.HeaderAtHeight(tip); err == nil {
		var header wire.BlockHeader
		if err := header.Deserialize(bytes.NewReader(raw)); err == nil {
			tipTime := header.Timestamp.UTC()
			lag := int(time.Since(header.Timestamp).Seconds())
			if lag < 0 {
				lag = 0
			}
			info["tip_time"] = tipTime.Format(time.RFC3339)
			info["sync_lag_secs"] = lag
			if !s.headersInSync() {
				warnings = append(warnings, fmt.Sprintf("headers are stale (sync lag %ds)", lag))
			}
		}
	}
	if s.headerSyncStatus != nil {
		sync := s.headerSyncStatus()
		if sync.LastError != "" {
			syncErr := errors.New(sync.LastError)
			sync.LastError = publicerr.Message(syncErr, headers.PublicErrorText(syncErr))
		}
		if !operator {
			sync.LastSource = headers.SourceKind(sync.LastSource)
		}
		info["sync"] = sync
		if sync.LastError != "" {
			warnings = append(warnings, "latest header sync failed: "+sync.LastError)
		}
	}
	// Observe-only: headers whose bits differ from the exact difficulty
	// algorithm are counted here and kept, so this never adds a warning.
	if dc, ok := s.headerStore.(interface {
		DifficultyCheck() headers.DifficultyCheckStats
	}); ok {
		info["difficulty_check"] = dc.DifficultyCheck()
	}
	warnings = append(warnings, s.headerIntegrity(info)...)
	return info, warnings
}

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
