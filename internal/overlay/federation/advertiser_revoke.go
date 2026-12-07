package federation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/nodeaction"
)

// ErrNoSpendableAdvertisements means every advertisement passed to
// RevokeAdvertisements lacks stored BEEF, so none can be spent.
var ErrNoSpendableAdvertisements = errors.New("no advertisement with stored BEEF to revoke")

// RevokeAdvertisements builds one transaction that spends every supplied
// advertisement, matching the canonical WalletAdvertiser behavior. An
// advertisement with no BEEF is skipped (logged once with a count); if every
// one is skipped no transaction is built and ErrNoSpendableAdvertisements is
// returned.
func (a *Advertiser) RevokeAdvertisements(ads []*oa.Advertisement) (overlay.TaggedBEEF, error) {
	if a == nil || a.Wallet == nil {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: nil wallet")
	}
	if len(ads) == 0 {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: no advertisements to revoke")
	}
	// An advert with no BEEF cannot be spent (its output is gone), and one such
	// advert must not block the rest of the batch.
	spendable := make([]*oa.Advertisement, 0, len(ads))
	skipped := 0
	for i, ad := range ads {
		if ad == nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: nil ad at index %d", i)
		}
		if len(ad.Beef) == 0 {
			skipped++
			slog.Debug("federation: advertiser: skipping advertisement with no BEEF", "protocol", ad.Protocol, "name", ad.TopicOrService, "output_index", ad.OutputIndex)
			continue
		}
		spendable = append(spendable, ad)
	}
	if skipped > 0 {
		slog.Warn("federation: advertiser: skipped advertisements with no BEEF to revoke", "count", skipped)
	}
	if len(spendable) == 0 {
		return overlay.TaggedBEEF{}, ErrNoSpendableAdvertisements
	}
	ads = spendable
	ctx := context.Background()
	inputBEEF := transaction.NewBeef()
	inputs := make([]wallet.CreateActionInput, 0, len(ads))
	unlockers := make([]*pushdrop.Unlocker, 0, len(ads))
	outpoints := make([]transaction.Outpoint, 0, len(ads))
	topics := make([]string, 0, 2)
	topicSet := map[string]struct{}{}
	pd := pushdrop.PushDrop{Wallet: a.Wallet}
	for i, ad := range ads {
		if ad == nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: nil ad at index %d", i)
		}
		beef, _, txid, err := transaction.ParseBeef(ad.Beef)
		if err != nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: ad %d txid: %w", i, err)
		}
		if beef == nil || txid == nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: ad %d BEEF has no subject", i)
		}
		if err := inputBEEF.MergeBeef(beef); err != nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: merge ad %d BEEF: %w", i, err)
		}
		protocolID := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(ad.Protocol.ID())}
		if protocolID.Protocol == "" {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: invalid overlay protocol id %q at index %d", ad.Protocol, i)
		}
		unlocker := pd.Unlock(ctx, protocolID, "1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, wallet.SignOutputsAll, false)
		outpoint := transaction.Outpoint{Txid: *txid, Index: ad.OutputIndex}
		outpoints = append(outpoints, outpoint)
		unlockers = append(unlockers, unlocker)
		inputs = append(inputs, wallet.CreateActionInput{
			Outpoint:              outpoint,
			InputDescription:      fmt.Sprintf("Revoke a %s advertisement for %s", ad.Protocol, ad.TopicOrService),
			UnlockingScriptLength: unlocker.EstimateLength(),
		})
		if ad.Protocol == overlay.ProtocolSHIP {
			if _, exists := topicSet["tm_ship"]; !exists {
				topicSet["tm_ship"] = struct{}{}
				topics = append(topics, "tm_ship")
			}
		} else if ad.Protocol == overlay.ProtocolSLAP {
			if _, exists := topicSet["tm_slap"]; !exists {
				topicSet["tm_slap"] = struct{}{}
				topics = append(topics, "tm_slap")
			}
		}
	}
	inputBytes, err := inputBEEF.Bytes()
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: encode revoke input BEEF: %w", err)
	}
	res, err := a.Wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "SHIP/SLAP advertisement revocation",
		Labels:      []string{nodeaction.Label},
		Inputs:      inputs,
		InputBEEF:   inputBytes,
	}, "")
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: create revoke action: %w", err)
	}
	if res == nil || res.SignableTransaction == nil || len(res.SignableTransaction.Tx) == 0 {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: revoke action returned no signable transaction")
	}
	_, signableTx, _, err := transaction.ParseBeef(res.SignableTransaction.Tx)
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: parse signable revoke tx: %w", err)
	}
	if signableTx == nil {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: signable revoke transaction has no subject")
	}
	spends := make(map[uint32]wallet.SignActionSpend, len(ads))
	for i, outpoint := range outpoints {
		inputIndex := findInput(signableTx, outpoint)
		if inputIndex < 0 {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: revoke transaction missing advertisement input %s", outpoint.String())
		}
		unlockingScript, err := unlockers[i].Sign(signableTx, inputIndex)
		if err != nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: sign revoke input %d: %w", i, err)
		}
		spends[uint32(inputIndex)] = wallet.SignActionSpend{UnlockingScript: unlockingScript.Bytes()} // #nosec G115 -- inputIndex is non-negative above.
	}
	signRes, err := a.Wallet.SignAction(ctx, wallet.SignActionArgs{Reference: res.SignableTransaction.Reference, Spends: spends}, "")
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: sign revoke action: %w", err)
	}
	if signRes == nil || len(signRes.Tx) == 0 {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: revoke action returned no signed transaction")
	}
	beefBytes, err := encodeBEEF(signRes.Tx)
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: encode signed revoke transaction: %w", err)
	}
	return overlay.TaggedBEEF{Beef: beefBytes, Topics: topics}, nil
}

func findInput(tx *transaction.Transaction, outpoint transaction.Outpoint) int {
	for i, input := range tx.Inputs {
		if input.SourceTXID != nil && input.SourceTXID.IsEqual(&outpoint.Txid) && input.SourceTxOutIndex == outpoint.Index {
			return i
		}
	}
	return -1
}
