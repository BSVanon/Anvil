package main

import (
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"slices"
)

func (g *advertMintGate) noteFunding(unavailable bool, unconfirmed ...bool) {
	if g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.fundingUnavailable = unavailable
		g.fundingUnconfirmed = len(unconfirmed) > 0 && unconfirmed[0]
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
	switch {
	case g.journalUnavailable:
		reason = doctor.AdvertJournalUnavailableReason
	case g.fundingUnavailable && g.fundingUnconfirmed:
		reason = doctor.AdvertFundingUnconfirmedReason
	case g.fundingUnavailable:
		reason = doctor.AdvertFundingReason
	case g.journalHasPendingMint():
		reason = mintReasonPending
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
	return reason, g.st.Streak, g.st.NextAllowed, g.fundingUnavailable
}

func (g *advertMintGate) journalHasPendingMint() bool {
	if g.src.automatic == nil {
		return false
	}
	entries, err := g.src.automatic.poster.Entries()
	return err == nil && slices.ContainsFunc(entries, func(entry nodepost.Entry) bool {
		return entry.Kind == nodepost.Mint && !entry.LocalAdmitted
	})
}
