package federation

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (a *Advertiser) hydrateAdvertisements(ctx context.Context, refs []types.UTXOReference, protocol overlay.Protocol, topic string, liveOnly bool) []*oa.Advertisement {
	out := make([]*oa.Advertisement, 0, len(refs))
	for _, ref := range refs {
		ad, err := a.hydrateAdvertisement(ctx, ref, protocol, topic, liveOnly)
		if err == nil && ad != nil {
			out = append(out, ad)
		}
	}
	return out
}

func (a *Advertiser) loadCanonicalRecord(ctx context.Context, ref types.UTXOReference, protocol overlay.Protocol) (string, string, error) {
	switch protocol {
	case overlay.ProtocolSHIP:
		hits, err := a.SHIPStore.FindRecord(ctx, types.SHIPQuery{Domain: &a.HostingURL})
		if err != nil {
			return "", "", fmt.Errorf("query SHIP fallback: %w", err)
		}
		for _, hit := range hits {
			if hit.Txid == ref.Txid && hit.OutputIndex == ref.OutputIndex {
				rec, err := a.SHIPStore.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
				if err != nil || rec == nil {
					return "", "", err
				}
				return rec.Topic, rec.IdentityKey, nil
			}
		}
	case overlay.ProtocolSLAP:
		hits, err := a.SLAPStore.FindRecord(ctx, types.SLAPQuery{Domain: &a.HostingURL})
		if err != nil {
			return "", "", fmt.Errorf("query SLAP fallback: %w", err)
		}
		for _, hit := range hits {
			if hit.Txid == ref.Txid && hit.OutputIndex == ref.OutputIndex {
				rec, err := a.SLAPStore.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
				if err != nil || rec == nil {
					return "", "", err
				}
				return rec.Service, rec.IdentityKey, nil
			}
		}
	}
	return "", "", nil
}

func (a *Advertiser) hydrateAdvertisement(ctx context.Context, ref types.UTXOReference, protocol overlay.Protocol, topic string, liveOnly bool) (*oa.Advertisement, error) {
	if ref.OutputIndex < 0 {
		return nil, fmt.Errorf("negative output index %d", ref.OutputIndex)
	}
	name, identityKey, err := a.loadCanonicalRecord(ctx, ref, protocol)
	if err != nil {
		return nil, fmt.Errorf("load canonical record: %w", err)
	}
	if name == "" {
		return nil, errors.New("no local SHIP/SLAP record for outpoint")
	}
	ad := &oa.Advertisement{Protocol: protocol, IdentityKey: identityKey, Domain: a.HostingURL, TopicOrService: name, OutputIndex: uint32(ref.OutputIndex)} // #nosec G115 -- checked above.
	if a.AnvilStorage != nil {
		if outpoint, ok := recordOutpoint(ref.Txid, ref.OutputIndex); ok {
			out, err := a.AnvilStorage.FindOutput(ctx, outpoint, &topic, nil, true)
			if liveOnly && errors.Is(err, engine.ErrNotFound) {
				return nil, err
			}
			if err == nil && out != nil && out.Beef != nil {
				if liveOnly && advertisementTxOutput(out.Beef, *outpoint) == nil {
					return nil, engine.ErrNotFound
				}
				if bytes, err := out.Beef.Bytes(); err == nil {
					ad.Beef = bytes
				}
			}
		}
	}
	return ad, nil
}

func txidFromBEEF(beefBytes []byte) (*chainhash.Hash, error) {
	_, _, txid, err := transaction.ParseBeef(beefBytes)
	if err != nil {
		return nil, fmt.Errorf("parse BEEF: %w", err)
	}
	if txid == nil {
		return nil, errors.New("BEEF contains no subject transaction")
	}
	return txid, nil
}

func encodeBEEF(walletTx []byte) ([]byte, error) {
	beef, _, txid, err := transaction.ParseBeef(walletTx)
	if err != nil {
		return nil, fmt.Errorf("parse wallet BEEF: %w", err)
	}
	if beef == nil || txid == nil {
		return nil, errors.New("wallet returned empty BEEF")
	}
	return beef.AtomicBytes(txid)
}
