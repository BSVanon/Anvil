package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// publicationPlan is the hosted subset of overlay.publish_topics. Names not
// hosted yet are deliberately absent: an operator can declare them later
// without changing the publication policy.
type publicationPlan struct {
	ship []string
	slap []string
}

type publicationTrackers struct {
	ship []string
	slap []string
}

type chosenPublicationTransaction struct {
	protocol overlay.Protocol
	tagged   overlay.TaggedBEEF
	mint     bool // an advertisement create, not a revoke
}

// publicationDeliveryTrackers intentionally ignores named peers. Each
// advertisement protocol reaches only its corresponding public trackers.
func publicationDeliveryTrackers(cfg *config.Config) publicationTrackers {
	ship, slap := resolveFederationTrackers(cfg, nil)
	return publicationTrackers{ship: ship, slap: slap}
}

func (t publicationTrackers) forProtocol(protocol overlay.Protocol) []string {
	if protocol == overlay.ProtocolSLAP {
		return t.slap
	}
	return t.ship
}

func planPublishedTopics(eng *engine.Engine, configured []string) (publicationPlan, []string) {
	managers := eng.ListTopicManagers()
	services := eng.ListLookupServiceProviders()
	plan := publicationPlan{}
	missing := make([]string, 0)
	seen := make(map[string]struct{}, len(configured))
	for _, name := range configured {
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		switch {
		case strings.HasPrefix(name, "tm_") && managers[name] != nil:
			plan.ship = append(plan.ship, name)
		case strings.HasPrefix(name, "ls_") && services[name] != nil:
			plan.slap = append(plan.slap, name)
		default:
			missing = append(missing, name)
		}
	}
	sort.Strings(plan.ship)
	sort.Strings(plan.slap)
	sort.Strings(missing)
	return plan, missing
}

func (p publicationPlan) wants(protocol overlay.Protocol, name string) bool {
	items := p.ship
	if protocol == overlay.ProtocolSLAP {
		items = p.slap
	}
	for _, item := range items {
		if item == name {
			return true
		}
	}
	return false
}

var errAdvertJournalUnavailable = errors.New(doctor.AdvertJournalUnavailableSummary)

func syncChosenAdvertisements(ctx context.Context, eng *engine.Engine, adv advertiser.Advertiser, plan publicationPlan, trackers publicationTrackers, gates ...*chosenMintGate) error {
	defer lockAdvertisementActions(adv)()
	actions := automaticAdvertActions(adv)
	if actions == nil || actions.poster == nil {
		return errAdvertJournalUnavailable
	}
	var gate *chosenMintGate
	if len(gates) > 0 {
		gate = gates[0]
	}
	retention := advertRetentionFor(adv)
	defer retention.pruneRemovals(ctx, slog.Default())
	actions.trackers, actions.retention = trackers, retention
	retryErr := actions.retryDelivery(ctx, eng, gate.mintGate(), slog.Default())
	// Reconcile even while admission is pending so doctor reports the
	// duplicate count and the node's own outputs stay public.
	unsubmitted, err := unadmittedPublications(actions, retention.snapshot())
	var buildErr, deliveryErr error
	if err == nil && unsubmitted == 0 {
		var built []chosenPublicationTransaction
		built, buildErr = chosenAdvertisementTransactions(adv, plan, gate)
		if len(built) > 0 {
			deliveryErr = actions.retryDelivery(ctx, eng, gate.mintGate(), slog.Default())
		}
	}
	reconcileErr := reconcilePublicAdvertisementOutputs(provenance.WithIngress(ctx, provenance.IngressPublic), eng.Storage, adv, gate.goodNeighbourStates()...)
	return errors.Join(retryErr, err, buildErr, deliveryErr, reconcileErr)
}

func chosenAdvertisementTransactions(adv advertiser.Advertiser, plan publicationPlan, gates ...*chosenMintGate) ([]chosenPublicationTransaction, error) {
	var gate *chosenMintGate
	if len(gates) > 0 {
		gate = gates[0]
	}
	cycleStarted := false
	transactions := make([]chosenPublicationTransaction, 0, 4)
	var buildErrors []error
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		toCreate, toRevoke, err := chosenAdvertisementChanges(adv, protocol, plan)
		if err != nil {
			buildErrors = append(buildErrors, err)
			continue
		}
		canCreate := len(toCreate) > 0 && !federationAdvertiserURLInvalid(adv)
		if canCreate && !cycleStarted {
			// Both protocols share the first mint gate decision in this cycle.
			gate.mintGate().StartCycle()
			defer gate.mintGate().EndCycle()
			cycleStarted = true
		}
		if canCreate && !gate.blocked() {
			tagged, err := adv.CreateAdvertisements(toCreate)
			if errors.Is(err, federation.ErrHostingURLNotAdvertisable) {
				continue
			} else if errors.Is(err, errAdvertRemoved) || errors.Is(err, errAdvertNotAdvertisable) {
				// No selected advertisements remain eligible for minting.
			} else if err != nil {
				buildErrors = append(buildErrors, fmt.Errorf("create %s advertisements: %w", protocol, err))
			} else {
				transactions = append(transactions, chosenPublicationTransaction{protocol: protocol, tagged: tagged, mint: true})
			}
		}
		if len(toRevoke) > 0 {
			tagged, err := adv.RevokeAdvertisements(toRevoke)
			if errors.Is(err, federation.ErrNoSpendableAdvertisements) {
				// Nothing the node can spend; not an error.
			} else if err != nil {
				buildErrors = append(buildErrors, fmt.Errorf("revoke %s advertisements: %w", protocol, err))
			} else {
				transactions = append(transactions, chosenPublicationTransaction{protocol: protocol, tagged: tagged})
			}
		}
	}
	return transactions, errors.Join(buildErrors...)
}

func chosenAdvertisementChanges(adv advertiser.Advertiser, protocol overlay.Protocol, plan publicationPlan) ([]*advertiser.AdvertisementData, []*advertiser.Advertisement, error) {
	find := adv.FindAllAdvertisements
	if live, ok := adv.(interface {
		FindLiveAdvertisements(overlay.Protocol) ([]*advertiser.Advertisement, error)
	}); ok {
		find = live.FindLiveAdvertisements
	}
	current, err := find(protocol)
	if err != nil {
		return nil, nil, fmt.Errorf("find %s advertisements: %w", protocol, err)
	}
	retention := advertRetentionFor(adv)
	retentionPolicy := sync.OnceValue(retention.snapshot)
	covered, err := coveredAdverts(automaticAdvertActions(adv))
	if err != nil {
		return nil, nil, err
	}
	present := make(map[string]struct{}, len(current))
	toRevoke := make([]*advertiser.Advertisement, 0, len(current))
	for _, ad := range current {
		if plan.wants(protocol, ad.TopicOrService) && !retentionPolicy().removed(protocol, ad.TopicOrService) {
			present[ad.TopicOrService] = struct{}{}
		} else if !covered[ad.TopicOrService] {
			toRevoke = append(toRevoke, ad)
		}
	}
	// Surplus duplicates of a listed name join the same revoke set, so a
	// protocol still builds at most one revoke transaction per cycle.
	if finder, ok := adv.(federation.SurplusFinder); ok {
		surplus, err := finder.SurplusAdvertisements(protocol, func(name string) bool { return plan.wants(protocol, name) })
		if err != nil {
			return nil, nil, fmt.Errorf("find surplus %s advertisements: %w", protocol, err)
		}
		for _, ad := range surplus {
			if !covered[ad.TopicOrService] {
				toRevoke = append(toRevoke, ad)
			}
		}
	}
	wanted := plan.ship
	if protocol == overlay.ProtocolSLAP {
		wanted = plan.slap
	}
	toCreate := make([]*advertiser.AdvertisementData, 0, len(wanted))
	for _, name := range wanted {
		if _, exists := present[name]; mintAdvertisableName(adv, protocol, name) && !exists && !covered[name] && !retentionPolicy().removed(protocol, name) {
			toCreate = append(toCreate, &advertiser.AdvertisementData{Protocol: protocol, TopicOrServiceName: name})
		}
	}
	return toCreate, toRevoke, nil
}

func quotedTopics(topics []string) []string {
	quoted := make([]string, 0, len(topics))
	for _, topic := range topics {
		quoted = append(quoted, fmt.Sprintf("%q", topic))
	}
	return quoted
}

func unadmittedPublications(actions *automaticAdverts, retention advertRetentionSnapshot) (int, error) {
	entries, err := actions.poster.Entries()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if entry.LocalAdmitted || entry.Stage == nodepost.StageIntent ||
			entry.Stage == nodepost.StageSigned && entry.Replacement != nil || removedMint(entry, retention) ||
			// A withdrawal waits for settlement, not admission; a lost one
			// only keeps coverage, and a linked one waits for its parent.
			entry.Withdrawal() && !entry.SettledAsOurs() || entry.Intent != nil && entry.Intent.Parent != "" {
			continue
		}
		// An unadmitted import is not counted here: build blocks its own
		// names, or every name while its names cannot be read.
		switch entry.Kind {
		case nodepost.Mint, nodepost.AutomaticWithdrawal:
			count++
		}
	}
	return count, nil
}
