package main

import (
	"log/slog"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
)

// chosenMintGate applies the daily advert mint limit to the publish_topics
// path. Creates go through limitedAdvertiser (reserve, commit, rollback per
// advert); the gate only stops the create calls while the limit is tripped and
// logs the trip once per window. Revocations are never gated.
type chosenMintGate struct {
	state  *goodneighbour.State
	logger *slog.Logger
	logged atomic.Bool
}

func newChosenMintGate(state *goodneighbour.State, logger *slog.Logger) *chosenMintGate {
	if state == nil {
		return nil
	}
	return &chosenMintGate{state: state, logger: logger}
}

// blocked reports whether creates must be skipped. A nil gate never blocks.
func (g *chosenMintGate) blocked() bool {
	if g == nil {
		return false
	}
	if !g.state.AdvertLimitTripped() {
		g.logged.Store(false)
		return false
	}
	if g.logged.CompareAndSwap(false, true) && g.logger != nil {
		g.logger.Warn("advertisement mint limit reached; selected advertisements are not created until the next window")
	}
	return true
}

func (g *chosenMintGate) goodNeighbourStates() []*goodneighbour.State {
	if g == nil {
		return nil
	}
	return []*goodneighbour.State{g.state}
}

// limitChosenAdvertiser wraps adv with the mint limit when a state exists.
func limitChosenAdvertiser(adv *federation.Advertiser, state *goodneighbour.State) advertiser.Advertiser {
	if state == nil {
		return adv
	}
	return limitedAdvertiser{
		Advertiser: adv, reserve: state.ReserveAdverts,
		commit: state.CommitAdverts, rollback: state.RollbackAdverts,
	}
}
