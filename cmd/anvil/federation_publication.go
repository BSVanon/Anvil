package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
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

func syncChosenAdvertisements(ctx context.Context, eng *engine.Engine, adv advertiser.Advertiser, plan publicationPlan, trackers publicationTrackers, ledger *publication.Ledger, gates ...*chosenMintGate) error {
	var gate *chosenMintGate
	if len(gates) > 0 {
		gate = gates[0]
	}
	retention := advertRetentionFor(adv)
	defer retention.pruneRemovals(ctx, slog.Default())
	var syncErrors []error
	if err := retryPublicationDeliveries(ctx, eng, ledger, gate.mintGate(), retention); err != nil {
		syncErrors = append(syncErrors, err)
	}
	// Reconcile runs every cycle, even while deliveries are pending: it sets
	// the doctor duplicate count and marks own outputs public.
	reconcile := func() {
		if err := reconcilePublicAdvertisementOutputs(provenance.WithIngress(ctx, provenance.IngressPublic), eng.Storage, adv, gate.goodNeighbourStates()...); err != nil {
			syncErrors = append(syncErrors, err)
		}
	}
	unsubmitted, err := ledger.UnsubmittedCount(retention.reviewPublication(""))
	if err != nil {
		syncErrors = append(syncErrors, err)
		reconcile()
		return errors.Join(syncErrors...)
	}
	if unsubmitted > 0 {
		// No new mint or revoke transactions while deliveries are pending.
		reconcile()
		return errors.Join(syncErrors...)
	}
	transactions, err := chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil {
		syncErrors = append(syncErrors, err)
	}
	for _, tx := range transactions {
		if err := submitPublishedAdvertisement(ctx, eng, ledger, tx.tagged, tx.protocol, trackers.forProtocol(tx.protocol), gate.mintGate(), tx.mint, retention); err != nil {
			syncErrors = append(syncErrors, err)
		}
	}
	reconcile()
	return errors.Join(syncErrors...)
}

func chosenAdvertisementTransactions(adv advertiser.Advertiser, plan publicationPlan, gates ...*chosenMintGate) ([]chosenPublicationTransaction, error) {
	var gate *chosenMintGate
	if len(gates) > 0 {
		gate = gates[0]
	}
	// One cycle: the mint gate judges it once, so SHIP and SLAP both go ahead.
	gate.mintGate().StartCycle()
	defer gate.mintGate().EndCycle()
	transactions := make([]chosenPublicationTransaction, 0, 4)
	var buildErrors []error
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		toCreate, toRevoke, err := chosenAdvertisementChanges(adv, protocol, plan)
		if err != nil {
			buildErrors = append(buildErrors, err)
			continue
		}
		if len(toCreate) > 0 && !federationAdvertiserURLInvalid(adv) && !gate.blocked() {
			tagged, err := adv.CreateAdvertisements(toCreate)
			if errors.Is(err, federation.ErrHostingURLNotAdvertisable) {
				continue
			} else if errors.Is(err, errAdvertRemoved) {
				// A removal after selection cancels these mints.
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
	current, err := adv.FindAllAdvertisements(protocol)
	if err != nil {
		return nil, nil, fmt.Errorf("find %s advertisements: %w", protocol, err)
	}
	retention := advertRetentionFor(adv)
	s := retention.snapshot()
	present := make(map[string]struct{}, len(current))
	toRevoke := make([]*advertiser.Advertisement, 0, len(current))
	for _, ad := range current {
		if plan.wants(protocol, ad.TopicOrService) && !s.removed(protocol, ad.TopicOrService) {
			present[ad.TopicOrService] = struct{}{}
		} else {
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
		toRevoke = append(toRevoke, surplus...)
	}
	wanted := plan.ship
	if protocol == overlay.ProtocolSLAP {
		wanted = plan.slap
	}
	toCreate := make([]*advertiser.AdvertisementData, 0, len(wanted))
	for _, name := range wanted {
		if _, exists := present[name]; !exists && !s.removed(protocol, name) {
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
