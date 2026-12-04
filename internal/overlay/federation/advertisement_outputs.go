package federation

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// AdvertisementOutput identifies one of this node's current advertisements in
// overlay storage. Topic is the storage topic, not the advertised topic or
// service name carried inside the token.
type AdvertisementOutput struct {
	Topic         string
	Outpoint      transaction.Outpoint
	LockingScript *script.Script
}

// AdvertisementOutputFinder preserves the outpoint information that the
// canonical Advertisement type cannot represent when an old record has no
// BEEF from which to recover its transaction ID.
type AdvertisementOutputFinder interface {
	FindAllAdvertisementOutputs(protocol overlay.Protocol) ([]AdvertisementOutput, error)
}

var _ AdvertisementOutputFinder = (*Advertiser)(nil)

// FindAllAdvertisementOutputs returns this node's own advertisement outputs:
// lookup records whose domain is this node's hosting URL and whose identity
// key is this node's wallet identity. Anyone can sign a token that names this
// node's domain, so the domain alone does not make a record this node's.
func (a *Advertiser) FindAllAdvertisementOutputs(protocol overlay.Protocol) ([]AdvertisementOutput, error) {
	if a == nil {
		return nil, errors.New("federation: advertiser: nil receiver")
	}
	if a.HostingURL == "" {
		return []AdvertisementOutput{}, nil
	}

	ctx := context.Background()
	identityKey, err := a.identityKeyHex(ctx)
	if err != nil {
		return nil, err
	}
	domain := a.HostingURL
	var (
		refs  []types.UTXOReference
		topic string
	)
	switch protocol {
	case overlay.ProtocolSHIP:
		refs, err = a.SHIPStore.FindRecord(ctx, types.SHIPQuery{Domain: &domain, IdentityKey: &identityKey})
		topic = "tm_ship"
	case overlay.ProtocolSLAP:
		refs, err = a.SLAPStore.FindRecord(ctx, types.SLAPQuery{Domain: &domain, IdentityKey: &identityKey})
		topic = "tm_slap"
	default:
		return nil, fmt.Errorf("federation: advertiser: unsupported protocol %q", protocol)
	}
	if err != nil {
		return nil, fmt.Errorf("federation: advertiser: find %s outputs: %w", protocol, err)
	}

	out := make([]AdvertisementOutput, 0, len(refs))
	orphans := 0
	for _, ref := range refs {
		if ref.OutputIndex < 0 {
			return nil, fmt.Errorf("federation: advertiser: negative output index %d", ref.OutputIndex)
		}
		txid, err := chainhash.NewHashFromHex(ref.Txid)
		if err != nil {
			return nil, fmt.Errorf("federation: advertiser: invalid output txid %q: %w", ref.Txid, err)
		}
		item := AdvertisementOutput{
			Topic: topic,
			Outpoint: transaction.Outpoint{
				Txid:  *txid,
				Index: uint32(ref.OutputIndex), // #nosec G115 -- negative checked above.
			},
		}
		item.LockingScript, err = a.advertisementLockingScript(ctx, item.Outpoint, topic)
		if errors.Is(err, engine.ErrNotFound) {
			// The record outlived its output (a prune or partial write). It is
			// not a live advert, so it is skipped rather than stopping the pass.
			orphans++
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("federation: advertiser: read %s output script: %w", protocol, err)
		}
		out = append(out, item)
	}
	if orphans > 0 {
		slog.Warn("federation: advertiser: skipped advertisement records whose output is gone", "protocol", protocol, "count", orphans)
	}
	return out, nil
}

func (a *Advertiser) advertisementLockingScript(ctx context.Context, outpoint transaction.Outpoint, topic string) (*script.Script, error) {
	if a.AnvilStorage == nil {
		return nil, nil
	}
	out, err := a.AnvilStorage.FindOutput(ctx, &outpoint, &topic, nil, true)
	if err != nil {
		return nil, err
	}
	if out == nil || out.Beef == nil {
		return nil, nil
	}
	tx := out.Beef.FindTransaction(outpoint.Txid.String())
	if tx == nil || int(outpoint.Index) >= len(tx.Outputs) || tx.Outputs[outpoint.Index] == nil {
		return nil, errors.New("advertisement transaction output is absent")
	}
	return tx.Outputs[outpoint.Index].LockingScript, nil
}

// identityKeyHex is the identity key as the canonical SHIP and SLAP lookups
// store it: lowercase hex of the compressed key in token field 1, the same
// key CreateAdvertisements writes there.
func (a *Advertiser) identityKeyHex(ctx context.Context) (string, error) {
	if a.Wallet == nil {
		return "", errors.New("federation: advertiser: no wallet")
	}
	res, err := a.Wallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return "", fmt.Errorf("federation: advertiser: identity key: %w", err)
	}
	if res == nil || res.PublicKey == nil {
		return "", errors.New("federation: advertiser: wallet returned no identity key")
	}
	return hex.EncodeToString(res.PublicKey.Compressed()), nil
}
