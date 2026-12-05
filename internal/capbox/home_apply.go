package capbox

import (
	"bytes"
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// HomeApplyOutcome says what applying one home copy did at this home.
type HomeApplyOutcome int

const (
	// HomeCopyUnchanged: the copy was already present (or superseded); only
	// its provenance floor may have been merged.
	HomeCopyUnchanged HomeApplyOutcome = iota
	// HomeCopyStored: the copy was stored for the first time here.
	HomeCopyStored
	// HomeCopyNotKept: the copy was valid and applied, but retention dropped
	// it on arrival, so nothing new is held and nothing is forwarded.
	HomeCopyNotKept
)

// HomeApplyResult is the outcome of applying one home copy and the stored
// provenance floor that now governs it.
type HomeApplyResult struct {
	Outcome HomeApplyOutcome
	Floor   envelope.EgressFloor
}

// ApplyHomeSetup applies a newer setup snapshot and reports whether it was
// applied.
func (s *Store) ApplyHomeSetup(copy HomeSetupCopy) (bool, error) {
	result, err := s.ApplyHomeSetupResult(copy)
	return result.Outcome == HomeCopyStored, err
}

// ApplyHomeSetupResult is ApplyHomeSetup with the stored floor that governs
// the box afterwards: the incoming floor merged with what this home already
// held for the box, so a forward of the copy is held to the stored floor.
func (s *Store) ApplyHomeSetupResult(copy HomeSetupCopy) (HomeApplyResult, error) {
	result := HomeApplyResult{Floor: copy.EgressFloor}
	applied, err := s.applyHomeSetup(copy, &result.Floor)
	if applied {
		result.Outcome = HomeCopyStored
	}
	return result, err
}

// homeSetupTieWins decides an equal-version race between two live snapshots.
// A revoked snapshot wins over an unrevoked one, so a revocation at one home
// is never undone by a rotation at another; snapshots alike in that respect
// converge on the lexicographically larger canonical form.
func homeSetupTieWins(incoming, local HomeSetupCopy) bool {
	if (incoming.RevokedAt != 0) != (local.RevokedAt != 0) {
		return incoming.RevokedAt != 0
	}
	incomingRaw, incomingErr := json.Marshal(incoming)
	localRaw, localErr := json.Marshal(local)
	return incomingErr == nil && localErr == nil && bytes.Compare(incomingRaw, localRaw) > 0
}
