package main

import (
	"context"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func (rt *nodeRuntime) adminConfig() api.AdminConfig {
	rt.buildOps()
	mode := rt.cfg.Node.Mode
	if mode == "" {
		mode = "standard"
	}
	store := settings.NewStore(rt.configPath, config.Config{}, func(data []byte) (any, error) {
		return config.Parse(data)
	}).WithWriteCheck(settingsWriteCheck) // a storage cap the disk cannot hold, or a bad alert label, is refused
	bootSettings := settings.CaptureRestartValues(rt.cfg)
	doctorInputs := baseDoctorInputs(rt.cfg)
	doctorInputs.PaymentsConfigured = false // The API resolves live payment applicability.
	identityEvidenceState := func() string { return health.IdentityEvidenceClosed }
	identityIndexReady := func() bool { return false }
	doctorInputs.IdentityIndex = func() health.IdentityIndexStatus {
		return health.IdentityIndexStatus{State: health.IdentityIndexClosed, Outcome: "not_run"}
	}
	if rt.identityLookup != nil {
		doctorInputs.IdentityEvidence = rt.identityLookup.IdentityEvidenceStatus
		doctorInputs.IdentityIndex = rt.identityLookup.IdentityIndexStatus
		identityIndexReady = rt.identityLookup.IdentityIndexReady
		identityEvidenceState = rt.identityLookup.IdentityEvidenceState
	} else {
		doctorInputs.IdentityEvidence = func() health.IdentityEvidenceStatus {
			return health.IdentityEvidenceStatus{State: health.IdentityEvidenceClosed, Disabled: true}
		}
	}
	var unconfirmed func(context.Context, map[string]uint64) (uint64, error)
	var repair func() (int64, int64, bool)
	if rt.nodeWallet != nil {
		unconfirmed = rt.nodeWallet.UnconfirmedBalance
		repair = func() (int64, int64, bool) {
			snap := rt.nodeWallet.ReconcileSnapshot()
			return snap.Outstanding, snap.BackfillTerminal, snap.Enabled
		}
	}
	admin := api.AdminConfig{
		WalletUnconfirmed: unconfirmed,
		WalletRepair:      repair,
		RestartNeededKeys: func() []string {
			// Use the same defaults and overlay as startup. Keep node status
			// available if the saved configuration cannot be loaded.
			saved, err := config.Load(rt.configPath)
			if err != nil {
				return nil
			}
			return bootSettings.ChangedKeys(saved)
		},
		Settings:              store,
		MeshClosureSource:     rt.cfg.Mesh.ClosureSource(),
		SettingsOverlayFile:   filepath.Join(rt.cfg.Node.DataDir, settings.OverlayFileName),
		Mode:                  mode,
		Warnings:              rt.cfg.Warnings,
		OperatorKeys:          rt.cfg.API.OperatorKeys,
		RootSitesFile:         rt.cfg.Gateway.SitesFile,
		OperatorSitesFile:     gateway.OperatorSitesFile(rt.cfg.Node.DataDir),
		RegistrationSitesFile: gateway.RegistrationFile(rt.cfg.Node.DataDir),
		SiteLimitsFile:        gateway.SiteLimitsFile(rt.cfg.Node.DataDir),
		GatewayAPIHost:        rt.cfg.Gateway.APIHost,
		UpgradeStatus: func() (any, error) {
			deps := autoUpdateDepsProvider()
			deps.paths.nodeDataDir = rt.cfg.Node.DataDir
			status, err := automaticUpdateStatus(deps)
			if err == nil {
				status.Advice = automaticStatusAdvice(deps, status)
			}
			return status, err
		},
		UpgradePatch: func(enabled *bool, delay *int64) (any, error) {
			deps := autoUpdateDepsProvider()
			if _, err := automaticUpdateTarget(deps, rt.cfg.Node.DataDir); err != nil {
				return nil, err
			}
			if _, err := updatepolicy.UpdateDesired(rt.cfg.Node.DataDir, enabled, delay, deps.now().UTC()); err != nil {
				return nil, err
			}
			deps.paths.nodeDataDir = rt.cfg.Node.DataDir
			return automaticUpdateStatus(deps)
		},
		Restart:               rt.requestRestart,
		SettingsRestartHour:   rt.cfg.Node.SettingsRestartHour,
		UpgradeInProgress:     upgradeInProgress,
		TxFolder:              rt.cfg.Content.TxFolder,
		DataDir:               rt.cfg.Node.DataDir,
		TxFolderMaxBytes:      rt.cfg.Content.TxFolderMaxBytes,
		TxFolderMinFreeBytes:  rt.cfg.Content.TxFolderMinFreeBytes,
		TopicDir:              filepath.Join(rt.cfg.Node.DataDir, "topics"),
		TopicReserved:         v3engine.ReservedTopicNames(),
		TopicBoot:             rt.declaredBoot,
		TopicHealth:           health.Default,
		TopicQuotaWarnPercent: rt.cfg.Overlay.TopicQuotaWarnPercent,
		TopicsEnabled:         rt.cfg.Overlay.Enabled,
		TopicRuleDeclared:     rt.cfg.API.AppPayments.TopicRuleSignerMap(),
		Doctor:                doctorInputs,
		IdentityEvidenceState: identityEvidenceState,
		IdentityIndexReady:    identityIndexReady,
		NodePostDoctor:        rt.nodePostDoctor,
		OpsDoctor:             rt.opsDoctor,
		WatchDoctor:           rt.watchDoctor,
		Watch:                 rt.adminWatch,
		PeerWatchWanted:       peerWatchWanted(rt.cfg.Ops, rt.identityPubHex),
		DoctorDefaultPrice:    rt.cfg.API.PaymentSatoshis,
		DoctorEndpointPrices:  rt.cfg.API.EndpointPrices,

		AdvertRetentionBootError: rt.advertRetentionBoot != nil,

		StoredBEEFUnreadable: rt.storedBEEFUnreadable(),
		UHRPLegacySubmits:    rt.uhrpLegacySubmits(),
		AlertTest:            rt.alertTestConfig(),
		DoctorRefresh: func() []doctor.Result {
			return doctorRefreshResults(rt.cfg)
		},
		RootObservation: rootObservationReader(rt.configPath),
		GoodNeighbour: func() goodneighbour.Snapshot {
			if rt.goodNeighbour == nil {
				return goodneighbour.Snapshot{}
			}
			return rt.goodNeighbour.Snapshot()
		},
		Advertisements: rt.advertOps,
		FederationAdvert: func() api.AdvertDoctorState {
			state := api.AdvertDoctorState{Advertising: federationPublicationEnabled(rt.cfg, rt.v3Eng != nil, len(sanitizeNamedPeers(rt.cfg.Overlay.NamedPeers)) > 0), PublicURL: rt.cfg.Node.PublicURL}
			state.PausedReason, state.FailureStreak, state.NextAllowed, state.FundingUnavailable = rt.advertMintGate.doctorState()
			return state
		},
	}
	if rt.anvilStore != nil {
		admin.TopicCompletion = rt.anvilStore
	}
	admin.RepairOverlayCompletion = rt.overlayCompletionRepair()
	return admin
}

func (rt *nodeRuntime) overlayCompletionRepair() func(context.Context) error {
	if rt.v3Eng == nil {
		return nil
	}
	return func(ctx context.Context) error { return v3engine.RepairOverlayCompletion(ctx, rt.v3Eng) }
}

// storedBEEFUnreadable reads the overlay store's count of undecodable stored
// BEEF records, or is nil while the overlay is off.
func (rt *nodeRuntime) storedBEEFUnreadable() func() int {
	if rt.anvilStore == nil {
		return nil
	}
	return rt.anvilStore.UnreadableBEEF
}

// uhrpLegacySubmits reads the count of current submits that admitted a legacy
// UHRP advert since start, or is nil while the overlay is off.
func (rt *nodeRuntime) uhrpLegacySubmits() func() int {
	if rt.v3Eng == nil {
		return nil
	}
	return topics.UHRPLegacySubmits
}
