package federation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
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
	if a == nil {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: nil wallet")
	}
	ctx := context.Background()
	if a.Automatic != nil {
		names := make([]string, 0, len(ads))
		var named []string
		topics := make(map[string]bool)
		for _, ad := range ads {
			if ad != nil && len(ad.Beef) != 0 {
				names = append(names, ad.TopicOrService)
				_, _, id, err := transaction.ParseBeef(ad.Beef)
				if err != nil || id == nil {
					return overlay.TaggedBEEF{}, errors.New("federation: invalid advertisement input")
				}
				named = append(named, (transaction.Outpoint{Txid: *id, Index: ad.OutputIndex}).String())
				switch ad.Protocol {
				case overlay.ProtocolSHIP:
					topics["tm_ship"] = true
				case overlay.ProtocolSLAP:
					topics["tm_slap"] = true
				}
			}
		}
		if len(names) == 0 {
			return overlay.TaggedBEEF{}, ErrNoSpendableAdvertisements
		}
		var admissionTopics []string
		for _, topic := range []string{"tm_ship", "tm_slap"} {
			if topics[topic] {
				admissionTopics = append(admissionTopics, topic)
			}
		}
		build := func(keep func([]byte) error) (overlay.TaggedBEEF, error) {
			action := &manualRevocationAction{keepReference: keep, automatic: true}
			return a.revokeAdvertisements(ctx, ads, a.Wallet, action)
		}
		if selected, ok := a.Automatic.(interface {
			WithdrawSelected(context.Context, []string, []string, []string, func(func([]byte) error) (overlay.TaggedBEEF, error)) (overlay.TaggedBEEF, error)
		}); ok {
			return selected.WithdrawSelected(ctx, names, admissionTopics, named, build)
		}
		return a.Automatic.Withdraw(ctx, names, admissionTopics, build)
	}
	return a.revokeAdvertisements(ctx, ads, a.Wallet, nil)
}

const ManualRevocationLabel = nodeaction.ManualAdvertLabel

// BuildRevocation signs without sending. keep records the wallet reference
// before the inputs are signed. The caller must record the BEEF before submit.
func (a *Advertiser) BuildRevocation(ctx context.Context, ads []*oa.Advertisement, signer *wallet.ProtoWallet, keep func([]byte) error) (overlay.TaggedBEEF, chainhash.Hash, error) {
	var unlockWallet wallet.Interface = a.Wallet
	if signer != nil {
		unlockWallet = revokeInputWallet{Interface: a.Wallet, signer: signer}
	}
	action := &manualRevocationAction{keepReference: keep}
	tagged, err := a.revokeAdvertisements(ctx, ads, unlockWallet, action)
	return tagged, action.txid, err
}

// BuildAutomaticRevocation signs a withdrawal of reserved advertisement inputs.
func (a *Advertiser) BuildAutomaticRevocation(ctx context.Context, ads []*oa.Advertisement, keep func([]byte) error) (overlay.TaggedBEEF, error) {
	return a.revokeAdvertisements(ctx, ads, a.Wallet, &manualRevocationAction{automatic: true, keepReference: keep})
}

// BuildReservedRevocation also checkpoints the full wallet input set before signing.
func (a *Advertiser) BuildReservedRevocation(ctx context.Context, ads []*oa.Advertisement, signer *wallet.ProtoWallet, keep func([]byte, []string) error) (overlay.TaggedBEEF, chainhash.Hash, error) {
	var unlockWallet wallet.Interface = a.Wallet
	if signer != nil {
		unlockWallet = revokeInputWallet{Interface: a.Wallet, signer: signer}
	}
	action := &manualRevocationAction{keepInputs: keep}
	tagged, err := a.revokeAdvertisements(ctx, ads, unlockWallet, action)
	return tagged, action.txid, err
}

type manualRevocationAction struct {
	keepReference func([]byte) error
	keepInputs    func([]byte, []string) error
	txid          chainhash.Hash
	automatic     bool
}

type revokeInputWallet struct {
	wallet.Interface
	signer *wallet.ProtoWallet
}

func (w revokeInputWallet) CreateSignature(ctx context.Context, args wallet.CreateSignatureArgs, originator string) (*wallet.CreateSignatureResult, error) {
	return w.signer.CreateSignature(ctx, args, originator)
}

func (a *Advertiser) revokeAdvertisements(ctx context.Context, ads []*oa.Advertisement, unlockWallet wallet.Interface, manual *manualRevocationAction) (overlay.TaggedBEEF, error) {
	if a.Wallet == nil {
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
	inputBEEF := transaction.NewBeef()
	inputs := make([]wallet.CreateActionInput, 0, len(ads))
	unlockers := make([]*pushdrop.Unlocker, 0, len(ads))
	outpoints := make([]transaction.Outpoint, 0, len(ads))
	topics := make([]string, 0, 2)
	topicSet := map[string]struct{}{}
	pd := pushdrop.PushDrop{Wallet: unlockWallet}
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
	noSend := true
	createOptions := &wallet.CreateActionOptions{NoSend: &noSend}
	signOptions := &wallet.SignActionOptions{NoSend: &noSend}
	labels := []string{nodeaction.Label}
	if manual != nil {
		if manual.automatic {
			labels = append(labels, nodeaction.AutomaticAdvertLabel)
		} else {
			labels = append(labels, ManualRevocationLabel)
		}
	}
	res, err := a.Wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "SHIP/SLAP advertisement revocation",
		Labels:      labels,
		Inputs:      inputs,
		InputBEEF:   inputBytes,
		Options:     createOptions,
	}, "")
	if manual != nil && res != nil && res.SignableTransaction != nil {
		ref := res.SignableTransaction.Reference
		if len(ref) == 0 {
			return overlay.TaggedBEEF{}, errors.New("federation: advertiser: revoke action returned no reference")
		}
		if manual.keepInputs != nil {
			var reserved []string
			_, tx, _, _ := transaction.ParseBeef(res.SignableTransaction.Tx)
			if tx != nil {
				for _, input := range tx.Inputs {
					if input.SourceTXID == nil {
						reserved = nil
						break
					}
					outpoint := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
					reserved = append(reserved, outpoint.String())
				}
			}
			if err := manual.keepInputs(ref, reserved); err != nil {
				return overlay.TaggedBEEF{}, err
			}
		} else if err := manual.keepReference(ref); err != nil {
			return overlay.TaggedBEEF{}, err
		}
	}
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
	signRes, err := a.Wallet.SignAction(ctx, wallet.SignActionArgs{Reference: res.SignableTransaction.Reference, Spends: spends, Options: signOptions}, "")
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: sign revoke action: %w", err)
	}
	if manual != nil && signRes != nil && len(signRes.Tx) != 0 {
		manual.txid = signRes.Txid
		return overlay.TaggedBEEF{Beef: signRes.Tx, Topics: topics}, nil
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
