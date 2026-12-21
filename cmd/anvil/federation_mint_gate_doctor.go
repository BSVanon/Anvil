package main

import "time"

// recordDoctorDecisionLocked tracks the first refusal for wallet repair in memory.
func (g *advertMintGate) recordDoctorDecisionLocked(reason string) {
	if reason != mintReasonRepair {
		g.repairPausedAt = nil
	} else if g.repairPausedAt == nil {
		now := g.now()
		g.repairPausedAt = &now
	}
}

// doctorState is a non-mutating snapshot of the gate's current pause and
// backoff state.
func (g *advertMintGate) doctorState() (string, int, time.Time, bool) {
	if g == nil {
		return "", 0, time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reason := ""
	repairPaused := false
	switch {
	case g.repairLocked():
		reason = mintReasonRepair
		repairPaused = g.repairPausedAt != nil && g.now().Sub(*g.repairPausedAt) >= 2*g.interval
	default:
		now := g.now()
		for _, m := range g.st.Mints {
			if m.Verdict == "" && now.Sub(m.At) < 2*g.interval {
				reason = mintReasonPending
				break
			}
		}
		if reason == "" && now.Before(g.st.NextAllowed) {
			reason = mintReasonBackoff
		}
	}
	return reason, g.st.Streak, g.st.NextAllowed, repairPaused
}
