package federation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type AdvertisementState string

const (
	AdvertisementCurrent     AdvertisementState = "current"
	AdvertisementStaleDomain AdvertisementState = "stale_domain"
	AdvertisementSurplus     AdvertisementState = "surplus"
	AdvertisementUnspendable AdvertisementState = "unspendable"
)

// OwnedAdvertisement is a local BRC-88 lookup record. The spend data stays
// internal even when the row is marshaled for the operator API.
type OwnedAdvertisement struct {
	Protocol       overlay.Protocol     `json:"protocol"`
	TopicOrService string               `json:"topic_or_service"`
	Domain         string               `json:"domain"`
	Outpoint       transaction.Outpoint `json:"outpoint"`
	State          AdvertisementState   `json:"state"`
	Advertisement  *oa.Advertisement    `json:"-"`
}

// LockAdvertisementActions serializes an operator selection and spend with
// the automatic publication pass over the same local stores.
func (a *Advertiser) LockAdvertisementActions() func() {
	if a == nil || a.SHIPStore == nil {
		return func() {}
	}
	a.SHIPStore.advertisementActions.Lock()
	return a.SHIPStore.advertisementActions.Unlock
}

// OwnedAdvertisements reads both lookup stores across all domains. An empty
// identity selects this node's BRC-88 identity. The same newest-per-tuple
// rule used by lookup determines the current spendable advertisement.
func (a *Advertiser) OwnedAdvertisements(ctx context.Context, identity string) ([]OwnedAdvertisement, error) {
	var err error
	if identity == "" {
		identity, err = a.IdentityKeyHex(ctx)
		if err != nil {
			return nil, err
		}
	}
	rows := make([]OwnedAdvertisement, 0)
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		found, err := a.ownedProtocol(ctx, protocol, identity)
		if err != nil {
			return nil, err
		}
		rows = append(rows, found...)
	}
	sort.Slice(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if left.Protocol != right.Protocol {
			return left.Protocol < right.Protocol
		}
		if left.TopicOrService != right.TopicOrService {
			return left.TopicOrService < right.TopicOrService
		}
		if left.Domain != right.Domain {
			return left.Domain < right.Domain
		}
		return left.Outpoint.String() < right.Outpoint.String()
	})
	return rows, nil
}

func (a *Advertiser) ownedProtocol(ctx context.Context, protocol overlay.Protocol, identity string) ([]OwnedAdvertisement, error) {
	var (
		refs   []types.UTXOReference
		lookup formulaLookup
		topic  string
		err    error
	)
	switch protocol {
	case overlay.ProtocolSHIP:
		refs, err = a.SHIPStore.FindRecord(ctx, types.SHIPQuery{IdentityKey: &identity})
		lookup, topic = shipFormulaLookup(nil, a.SHIPStore, normalizeAdvertURL), "tm_ship"
	case overlay.ProtocolSLAP:
		refs, err = a.SLAPStore.FindRecord(ctx, types.SLAPQuery{IdentityKey: &identity})
		lookup, topic = slapFormulaLookup(nil, a.SLAPStore, normalizeAdvertURL), "tm_slap"
	default:
		return nil, fmt.Errorf("unsupported advertisement protocol %q", protocol)
	}
	if err != nil {
		return nil, err
	}
	rows := make([]OwnedAdvertisement, 0, len(refs))
	var live []types.UTXOReference
	currentDomain := normalizeAdvertURL(a.HostingURL)
	for _, ref := range refs {
		outpoint, ok := referenceOutpoint(ref)
		if !ok {
			return nil, errors.New("invalid advertisement outpoint")
		}
		domain, name, owner, err := a.ownedRecord(ctx, protocol, ref)
		if err != nil {
			return nil, err
		}
		if owner != identity {
			continue // The lookup record may have been removed since FindRecord.
		}
		row := OwnedAdvertisement{Protocol: protocol, TopicOrService: name, Domain: domain, Outpoint: *outpoint, State: AdvertisementUnspendable}
		row.Advertisement, err = a.ownedSpendData(ctx, row, topic, identity)
		if err != nil {
			return nil, err
		}
		if row.Advertisement != nil {
			row.State = AdvertisementStaleDomain
			if normalizeAdvertURL(row.Domain) == currentDomain {
				row.State = AdvertisementSurplus
				live = append(live, ref)
			}
		}
		rows = append(rows, row)
	}
	kept, err := lookup.newestPerTuple(ctx, live)
	if err != nil {
		return nil, err
	}
	current := make(map[transaction.Outpoint]struct{}, len(kept))
	for _, ref := range kept {
		outpoint, _ := referenceOutpoint(ref)
		current[*outpoint] = struct{}{}
	}
	for i := range rows {
		if _, ok := current[rows[i].Outpoint]; ok && rows[i].State == AdvertisementSurplus {
			rows[i].State = AdvertisementCurrent
		}
	}
	return rows, nil
}

func (a *Advertiser) ownedRecord(ctx context.Context, protocol overlay.Protocol, ref types.UTXOReference) (domain, name, identity string, err error) {
	if protocol == overlay.ProtocolSHIP {
		rec, err := a.SHIPStore.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
		if err != nil || rec == nil {
			return "", "", "", err
		}
		return rec.Domain, rec.Topic, rec.IdentityKey, nil
	}
	rec, err := a.SLAPStore.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
	if err != nil || rec == nil {
		return "", "", "", err
	}
	return rec.Domain, rec.Service, rec.IdentityKey, nil
}

func (a *Advertiser) ownedSpendData(ctx context.Context, row OwnedAdvertisement, topic, identity string) (*oa.Advertisement, error) {
	unspent := false
	out, err := a.AnvilStorage.FindOutput(ctx, &row.Outpoint, &topic, &unspent, true)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if out == nil || out.Beef == nil {
		return nil, nil
	}
	output := advertisementTxOutput(out.Beef, row.Outpoint)
	if output == nil {
		return nil, nil
	}
	ad, err := ParseAdvertisement(output.LockingScript)
	if err != nil || ad.Protocol != row.Protocol || ad.IdentityKey != identity || ad.Domain != row.Domain || ad.TopicOrService != row.TopicOrService {
		return nil, nil
	}
	ad.OutputIndex = row.Outpoint.Index
	ad.Beef, err = out.Beef.AtomicBytes(&row.Outpoint.Txid)
	if err != nil {
		return nil, err
	}
	return ad, nil
}

// normalizeAdvertURL is used only for operator listing and selection.
func normalizeAdvertURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	switch {
	case port != "":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	if u.Path == "/" && u.RawPath == "" {
		u.Path = ""
	}
	return u.String()
}
