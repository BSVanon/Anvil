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
	mint   *advertMintGate // the shared mint gate; nil never blocks
}

// newChosenMintGate builds the gate for the publish_topics path. mint is the
// shared advertisement mint gate; both are optional.
func newChosenMintGate(state *goodneighbour.State, logger *slog.Logger, mint ...*advertMintGate) *chosenMintGate {
	g := &chosenMintGate{state: state, logger: logger}
	if len(mint) > 0 {
		g.mint = mint[0]
	}
	if state == nil && g.mint == nil {
		return nil
	}
	return g
}

// mintGate returns the shared mint gate, nil-safe.
func (g *chosenMintGate) mintGate() *advertMintGate {
	if g == nil {
		return nil
	}
	return g.mint
}

// blocked reports whether creates must be skipped. A nil gate never blocks.
func (g *chosenMintGate) blocked() bool {
	if g == nil {
		return false
	}
	if g.mint.Allow() != nil {
		return true
	}
	if g.state == nil || !g.state.AdvertLimitTripped() {
		g.logged.Store(false)
		return false
	}
	if g.logged.CompareAndSwap(false, true) && g.logger != nil {
		g.logger.Warn("advertisement mint limit reached; selected advertisements are not created until the next window")
	}
	return true
}

func (g *chosenMintGate) goodNeighbourStates() []*goodneighbour.State {
	if g == nil || g.state == nil {
		return nil
	}
	return []*goodneighbour.State{g.state}
}

// limitChosenAdvertiser wraps adv with the mint limit when a state exists.
func limitChosenAdvertiser(adv *federation.Advertiser, state *goodneighbour.State, mint ...*advertMintGate) advertiser.Advertiser {
	var gate *advertMintGate
	if len(mint) > 0 {
		gate = mint[0]
	}
	if state == nil && gate == nil {
		return adv
	}
	limited := limitedAdvertiser{Advertiser: adv, mint: gate}
	if state != nil {
		limited.tripped = state.AdvertLimitTripped
		limited.reserve, limited.commit, limited.rollback = state.ReserveAdverts, state.CommitAdverts, state.RollbackAdverts
	}
	return limited
}
