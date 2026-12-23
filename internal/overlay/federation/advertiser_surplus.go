package federation

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// SurplusFinder names this node's own advertisements that duplicate a newer
// one, so a caller can revoke them.
type SurplusFinder interface {
	SurplusAdvertisements(protocol overlay.Protocol, hosted func(name string) bool) ([]*oa.Advertisement, error)
}

var _ SurplusFinder = (*Advertiser)(nil)

// SurplusAdvertisements returns the node's own advertisements (this identity
// key, this domain) for names where hosted is true, minus the newest record of
// each (identity key, domain, topic or service). The newest is the one the
// lookup keeps (newestPerTuple, by record CreatedAt). Only records whose
// output is still stored count, so a newer record with no output never
// displaces the live advertisement. Another identity's or domain's records are
// never returned, because the query is limited to this node's own.
func (a *Advertiser) SurplusAdvertisements(protocol overlay.Protocol, hosted func(name string) bool) ([]*oa.Advertisement, error) {
	if a == nil {
		return nil, fmt.Errorf("federation: advertiser: nil receiver")
	}
	if a.HostingURL == "" || a.Wallet == nil || hosted == nil {
		return nil, nil
	}
	ctx := context.Background()
	identityKey, err := a.IdentityKeyHex(ctx)
	if err != nil {
		return nil, err
	}
	domain := a.HostingURL
	var (
		refs   []types.UTXOReference
		topic  string
		lookup formulaLookup
	)
	switch protocol {
	case overlay.ProtocolSHIP:
		refs, err = a.SHIPStore.FindRecord(ctx, types.SHIPQuery{Domain: &domain, IdentityKey: &identityKey})
		topic = "tm_ship"
		lookup = NewSHIPFormulaLookup(nil, a.SHIPStore).(formulaLookup)
	case overlay.ProtocolSLAP:
		refs, err = a.SLAPStore.FindRecord(ctx, types.SLAPQuery{Domain: &domain, IdentityKey: &identityKey})
		topic = "tm_slap"
		lookup = NewSLAPFormulaLookup(nil, a.SLAPStore).(formulaLookup)
	default:
		return nil, fmt.Errorf("federation: advertiser: unsupported protocol %q", protocol)
	}
	if err != nil {
		return nil, fmt.Errorf("federation: advertiser: find %s records: %w", protocol, err)
	}
	live := make([]types.UTXOReference, 0, len(refs))
	ads := make(map[types.UTXOReference]*oa.Advertisement, len(refs))
	for _, ref := range refs {
		ad, err := a.hydrateAdvertisement(ctx, ref, protocol, topic, true)
		if err != nil || ad == nil || len(ad.Beef) == 0 || !hosted(ad.TopicOrService) {
			continue
		}
		live = append(live, ref)
		ads[ref] = ad
	}
	kept, err := lookup.newestPerTuple(ctx, live)
	if err != nil {
		return nil, err
	}
	keep := make(map[types.UTXOReference]struct{}, len(kept))
	for _, ref := range kept {
		keep[ref] = struct{}{}
	}
	surplus := make([]*oa.Advertisement, 0, len(live)-len(kept))
	for _, ref := range live {
		if _, ok := keep[ref]; !ok {
			surplus = append(surplus, ads[ref])
		}
	}
	return surplus, nil
}
