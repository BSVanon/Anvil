package main

import (
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func newOverlayWithAdvertRetention(cfg *v3engine.Config, boot *operations.State, overlayExisted bool, logger *slog.Logger, identity ...string) (*engine.Engine, error) {
	var eng *engine.Engine
	loadErr, retentionErr := operations.LoadWithAdvertRetention(cfg.DeclaredDir, overlayExisted, func() (operations.State, error) {
		var err error
		eng, err = v3engine.New(cfg)
		return *boot, err
	}, func() ([]operations.AdvertNames, error) {
		if len(identity) == 0 {
			return nil, nil
		}
		return recoverAdvertNames(cfg, eng, identity[0])
	})
	if loadErr != nil {
		fatalf("v3 canonical engine: %v", loadErr)
	}
	if retentionErr != nil {
		logger.Warn("declared advertisement retention unavailable", "error_class", netguard.ErrorClass(retentionErr))
	}
	return eng, retentionErr
}

func wireV3FederationMint(cfg *config.Config, eng *engine.Engine, tracker *gaspstatus.Tracker, ship *federation.SHIPStorage, slap *federation.SLAPStorage, store *anvilstorage.Storage, nodeWallet wallet.Interface, mint *mintSources, logger *slog.Logger, states ...*goodneighbour.State) (func(), *advertMintGate, func(gaspDiscoveryPolicy)) {
	return wireV3FederationMintWithRetention(nil, cfg, eng, tracker, ship, slap, store, nodeWallet, mint, logger, states...)
}

func recoverAdvertNames(cfg *v3engine.Config, eng *engine.Engine, identity string) ([]operations.AdvertNames, error) {
	hosted := hostedAdvertNames(eng)
	reserved := v3engine.ReservedTopicNames()
	seen := make(map[operations.AdvertNames]bool)
	// Leave room for the JSON envelope and a 32-byte checksum encoded as
	// decimal strings. Validated names need no JSON escaping.
	size := len(`{"version":1,"names":[],"checksum":[]}`) + 32*4
	overflow := false
	var names []operations.AdvertNames
	err := federation.VisitLocalAdvertNames(cfg.SHIPStorage, cfg.SLAPStorage, cfg.HostingURL, identity, func(protocol overlay.Protocol, name string) bool {
		if slices.Contains(reserved, name) || hosted(protocol, name) {
			return true
		}
		var pair operations.AdvertNames
		switch {
		case protocol == overlay.ProtocolSHIP && declared.IsManagerName(name):
			pair.Manager = name
		case protocol == overlay.ProtocolSLAP && declared.IsServiceName(name):
			pair.Service = name
		default:
			return true
		}
		if seen[pair] {
			return true
		}
		size += len(`{"manager":"","service":""},`) + len(name)
		if size > operations.MaxAdvertRetentionBytes {
			overflow = true
			return false
		}
		seen[pair] = true
		names = append(names, pair)
		return true
	})
	if err != nil {
		return nil, err
	}
	if overflow {
		return nil, errors.New(operations.AdvertRetentionUnavailable)
	}
	names = operations.BindRefusedAdvertNames(cfg.DeclaredDir, names)
	slices.SortFunc(names, func(a, b operations.AdvertNames) int {
		if a.Manager != b.Manager {
			return strings.Compare(a.Manager, b.Manager)
		}
		return strings.Compare(a.Service, b.Service)
	})
	return names, nil
}

type advertNameMatch func(overlay.Protocol, string) bool

type advertRetention struct {
	dir        string
	wanted     advertNameMatch
	hosted     advertNameMatch
	bootErr    error
	advertiser *federation.Advertiser
	// Only boot-loaded names need in-memory suppression after pruning.
	completed []operations.AdvertNames
}

func retainDeclaredAdverts(adv advertiser.Advertiser, dataDir string, wanted advertNameMatch, bootErr *error, loaded ...advertNameMatch) advertiser.Advertiser {
	if bootErr == nil {
		return adv
	}
	// Both production paths already use the mint-limited advertiser.
	limited := adv.(limitedAdvertiser)
	hosted := wanted
	if len(loaded) > 0 {
		hosted = loaded[0]
	}
	limited.retention = &advertRetention{
		dir: filepath.Join(dataDir, "topics"), wanted: wanted, hosted: hosted,
		bootErr: *bootErr, advertiser: limited.Advertiser,
	}
	return limited
}

func hostedAdvertNames(eng *engine.Engine) func(overlay.Protocol, string) bool {
	managers, services := eng.ListTopicManagers(), eng.ListLookupServiceProviders()
	return func(protocol overlay.Protocol, name string) bool {
		if protocol == overlay.ProtocolSLAP {
			_, ok := services[name]
			return ok
		}
		_, ok := managers[name]
		return ok
	}
}

type advertRetentionSnapshot struct {
	names, removals []operations.AdvertNames
	pauseAll        bool
	firstUpgrade    bool
}

func (r *advertRetention) snapshot() advertRetentionSnapshot {
	if r == nil {
		return advertRetentionSnapshot{}
	}
	names, err := operations.ReadAdvertRetention(r.dir)
	removals, removeErr := operations.ReadAdvertRemovals(r.dir)
	firstUpgrade := r.bootErr != nil && r.bootErr.Error() == operations.AdvertRetentionUninitialized
	return advertRetentionSnapshot{
		names: names, removals: append(removals, r.completed...), firstUpgrade: firstUpgrade,
		pauseAll: err != nil || removeErr != nil || r.bootErr != nil && !firstUpgrade,
	}
}

func advertMatches(protocol overlay.Protocol, name string, pairs []operations.AdvertNames) bool {
	for _, pair := range pairs {
		if protocol == overlay.ProtocolSHIP && pair.Manager == name ||
			protocol == overlay.ProtocolSLAP && pair.Service == name {
			return true
		}
	}
	return false
}

func (s advertRetentionSnapshot) removed(protocol overlay.Protocol, name string) bool {
	return !slices.Contains(v3engine.ReservedTopicNames(), name) && advertMatches(protocol, name, s.removals)
}

func (r *advertRetention) pauses(protocol overlay.Protocol, name string, s advertRetentionSnapshot) bool {
	return s.pauseAll || s.firstUpgrade && !r.hosted(protocol, name) && !slices.Contains(v3engine.ReservedTopicNames(), name)
}

func (r *advertRetention) retained(protocol overlay.Protocol, name string, s advertRetentionSnapshot) bool {
	return r != nil && !r.hosted(protocol, name) && advertMatches(protocol, name, s.names)
}

func (r *advertRetention) protects(protocol overlay.Protocol, name string, s advertRetentionSnapshot) bool {
	return !s.removed(protocol, name) && (r.pauses(protocol, name, s) || r.retained(protocol, name, s))
}

// Keep selected adverts visible for the mint check. This does not change the
// SHIP/SLAP lookup services or the provenance output finder.
func (a limitedAdvertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*advertiser.Advertisement, error) {
	current, err := a.Advertiser.FindAllAdvertisements(protocol)
	if err != nil || a.retention == nil || len(current) == 0 {
		return current, err
	}
	s := a.retention.snapshot()
	visible := current[:0]
	for _, ad := range current {
		if a.retention.wanted(protocol, ad.TopicOrService) || !a.retention.protects(protocol, ad.TopicOrService, s) {
			visible = append(visible, ad)
		}
	}
	return visible, nil
}

func (a limitedAdvertiser) SurplusAdvertisements(protocol overlay.Protocol, hosted func(string) bool) ([]*advertiser.Advertisement, error) {
	s := a.retention.snapshot()
	return a.Advertiser.SurplusAdvertisements(protocol, func(name string) bool {
		return hosted(name) && !a.retention.protects(protocol, name, s) && !s.removed(protocol, name)
	})
}

func (a limitedAdvertiser) RevokeAdvertisements(ads []*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	if a.retention != nil {
		// The record may change after either reconciler selects candidates.
		s := a.retention.snapshot()
		eligible := make([]*advertiser.Advertisement, 0, len(ads))
		for _, ad := range ads {
			if ad == nil || !a.retention.protects(ad.Protocol, ad.TopicOrService, s) {
				eligible = append(eligible, ad)
			}
		}
		if len(eligible) == 0 {
			return overlay.TaggedBEEF{}, federation.ErrNoSpendableAdvertisements
		}
		ads = eligible
	}
	return a.Advertiser.RevokeAdvertisements(ads)
}

func advertRetentionFor(adv advertiser.Advertiser) *advertRetention {
	if limited, ok := adv.(limitedAdvertiser); ok {
		return limited.retention
	}
	return nil
}
