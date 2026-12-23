package main

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func TestChosenPublicationWithoutJournalRefusesBeforeWallet(t *testing.T) {
	f := newAdvertAdminFixture(t)
	old := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_old")
	adv := &chosenRecordingAdvertiser{}
	err := syncChosenAdvertisements(t.Context(), f.eng, adv, publicationPlan{ship: []string{"tm_new"}}, publicationTrackers{})
	if !errors.Is(err, errAdvertJournalUnavailable) || adv.createCalls != 0 || len(adv.revokeCalls) != 0 ||
		f.wallet.createCalls != 0 || f.wallet.signCalls != 0 {
		t.Fatalf("missing journal allowed chosen publication: %v", err)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_old"]}`, old)
	assertNoLegacyAdvertFiles(t, f.ops.DataDir)

	cfg := newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL)
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.PublishTopics = []string{"tm_ship"}
	stop, gate, _ := wireV3FederationMintWithRetention(nil, cfg, f.eng, nil, f.seed.ship, f.seed.slap,
		f.seed.store, f.adv.Wallet, nil, newFederationTestLogger())
	defer stop()
	adminDoctorAdvertFor(t, func() api.AdvertDoctorState {
		reason, streak, next, funding := gate.doctorState()
		return api.AdvertDoctorState{Advertising: true, PublicURL: cfg.Node.PublicURL,
			PausedReason: reason, FailureStreak: streak, NextAllowed: next, FundingUnavailable: funding}
	})
	cfg.API.AuthToken = "token"
	assertAdvertDoctorCLI(t, cfg, "  ⚠ "+doctor.AdvertJournalUnavailableSummary+
		" (paused "+doctor.AdvertJournalUnavailableReason+", failure streak 0, next allowed <nil>)\n")
}
