package api

import (
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// RootObservationReader reads this node's own root observation file. observed
// feeds the root-only rows; rows carries the doctor.root_observation row.
// Both are empty when no file exists.
type RootObservationReader func(now time.Time) (observed, rows []doctor.Result)

// addRootObservation adds this node's root observation to an operator
// collection. A scoped call never sees it, and a node without a reader or a
// file answers as before.
func (s *Server) addRootObservation(inputs *doctor.Inputs, scoped bool) {
	read := s.admin.cfg.RootObservation
	if scoped || read == nil {
		return
	}
	now := time.Now()
	if inputs.Now != nil {
		now = inputs.Now()
	}
	observed, rows := read(now)
	if len(observed) != 0 {
		inputs.RootObservation = append(slices.Clone(inputs.RootObservation), observed...)
	}
	inputs.LocalResults = append(inputs.LocalResults, rows...)
}
