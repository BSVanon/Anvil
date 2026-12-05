package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type walletAdvertisement struct {
	Advertisement
	Expiry int64
}

type advertExpectation struct {
	hostKey, hash []byte
	url, tag      string
	size          int64
}

func (a *Advertiser) advertisementSpendable(ctx context.Context, obj Object, outpoint string) (bool, error) {
	if outpoint == "" {
		return false, nil
	}
	if a == nil || a.wallet == nil {
		return false, errors.New("UHRP advertiser is unavailable")
	}
	outputs, err := a.matchingWalletAdvertisements(ctx, obj)
	if err != nil {
		return false, err
	}
	for _, output := range outputs {
		if output.Outpoint == outpoint {
			return true, nil
		}
	}
	return false, nil
}

// findWalletAdvertisement treats the wallet basket as the durable record of a
// finalized advert. It returns the farthest-expiring spendable output other
// than the advert currently recorded on the object.
func (a *Advertiser) findWalletAdvertisement(ctx context.Context, obj Object) (walletAdvertisement, bool, error) {
	outputs, err := a.matchingWalletAdvertisements(ctx, obj)
	if err != nil {
		return walletAdvertisement{}, false, err
	}
	var found walletAdvertisement
	for _, advert := range outputs {
		if advert.Outpoint == obj.AdvertOutpoint {
			continue
		}
		if obj.AdvertOutpoint != "" && !isRenewalSuccessor(advert, obj) {
			continue
		}
		if found.Outpoint == "" || advert.Expiry > found.Expiry {
			found = advert
		}
	}
	return found, found.Outpoint != "", nil
}

// isRenewalSuccessor reports that a recovered output may replace the current
// advert: its transaction spends the current advert's outpoint directly and
// its expiry is later than the object's. A second advert that leaves the
// current one unspent, or one that would move the expiry backwards, is not a
// renewal of this object, whatever its tag says.
func isRenewalSuccessor(advert walletAdvertisement, obj Object) bool {
	if advert.Expiry <= obj.Expiry {
		return false
	}
	current, err := transaction.OutpointFromString(obj.AdvertOutpoint)
	if err != nil {
		return false
	}
	_, tx, _, err := transaction.ParseBeef(advert.BEEF)
	if err != nil || tx == nil {
		return false
	}
	for _, input := range tx.Inputs {
		if input.SourceTXID != nil && input.SourceTXID.IsEqual(&current.Txid) && input.SourceTxOutIndex == current.Index {
			return true
		}
	}
	return false
}

func (a *Advertiser) matchingWalletAdvertisements(ctx context.Context, obj Object) ([]walletAdvertisement, error) {
	if a == nil || a.wallet == nil {
		return nil, errors.New("UHRP advertiser is unavailable")
	}
	expected, err := a.advertExpectation(ctx, obj)
	if err != nil {
		return nil, err
	}
	includeTags := true
	result, err := a.wallet.ListOutputs(ctx, wallet.ListOutputsArgs{
		Basket:       uhrpAdvertBasket,
		Tags:         []string{expected.tag},
		TagQueryMode: wallet.QueryModeAll,
		Include:      wallet.OutputIncludeEntireTransactions,
		IncludeTags:  &includeTags,
	}, "")
	if err != nil {
		return nil, fmt.Errorf("list UHRP advertisements: %w", err)
	}
	if result == nil {
		return nil, errors.New("list UHRP advertisements returned no result")
	}
	outputs := make([]walletAdvertisement, 0, len(result.Outputs))
	for _, output := range result.Outputs {
		if !output.Spendable {
			continue
		}
		advert, err := walletAdvertFromOutput(result.BEEF, output, expected)
		if err != nil {
			continue
		}
		outputs = append(outputs, advert)
	}
	return outputs, nil
}

func (a *Advertiser) advertExpectation(ctx context.Context, obj Object) (advertExpectation, error) {
	identity, err := a.wallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil || identity == nil || identity.PublicKey == nil {
		return advertExpectation{}, fmt.Errorf("get UHRP host identity: %w", err)
	}
	hash, err := hex.DecodeString(obj.Hash)
	if err != nil || len(hash) != 32 {
		return advertExpectation{}, errors.New("stored content hash is invalid")
	}
	return advertExpectation{
		hostKey: identity.PublicKey.Compressed(), hash: hash,
		url: a.publicURL + "/cdn/" + obj.ID, size: obj.Size,
		tag: "object_identifier_" + hex.EncodeToString([]byte(obj.ID)),
	}, nil
}

func walletAdvertFromOutput(raw []byte, output wallet.Output, expected advertExpectation) (walletAdvertisement, error) {
	if len(raw) == 0 {
		return walletAdvertisement{}, errors.New("wallet UHRP advertisement has no BEEF")
	}
	beef, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		return walletAdvertisement{}, fmt.Errorf("parse wallet UHRP BEEF: %w", err)
	}
	tx := beef.FindTransactionByHash(&output.Outpoint.Txid)
	if tx == nil || uint64(output.Outpoint.Index) >= uint64(len(tx.Outputs)) {
		return walletAdvertisement{}, errors.New("wallet UHRP advertisement output is missing")
	}
	parsed := pushdrop.Decode(tx.Outputs[output.Outpoint.Index].LockingScript)
	if parsed == nil {
		return walletAdvertisement{}, errors.New("wallet UHRP advertisement PushDrop is malformed")
	}
	expiry, err := ValidateUHRPAdvertFields(parsed.Fields, output.Tags, expected.hostKey, expected.hash, expected.url, expected.size, expected.tag)
	if err != nil {
		return walletAdvertisement{}, err
	}
	atomic, err := beef.AtomicBytes(&output.Outpoint.Txid)
	if err != nil {
		return walletAdvertisement{}, fmt.Errorf("encode wallet UHRP BEEF: %w", err)
	}
	return walletAdvertisement{
		Advertisement: Advertisement{Outpoint: output.Outpoint.String(), BEEF: atomic},
		Expiry:        int64(expiry),
	}, nil
}

// ValidateUHRPAdvertFields is the shared exact validator for storage wallet
// lookup and overlay admission. It rejects a tag-only wallet match unless all
// five canonical PushDrop fields name the same host, object and content.
func ValidateUHRPAdvertFields(fields [][]byte, tags []string, hostKey, hash []byte, url string, size int64, objectTag string) (uint64, error) {
	if len(fields) < 5 {
		return 0, fmt.Errorf("wallet UHRP advertisement PushDrop has %d fields", len(fields))
	}
	if !bytes.Equal(fields[0], hostKey) || !bytes.Equal(fields[1], hash) || string(fields[2]) != url {
		return 0, errors.New("wallet UHRP advertisement fields do not match the stored object")
	}
	expiry, err := util.NewReader(fields[3]).ReadVarInt()
	if err != nil || expiry == 0 || expiry > math.MaxInt64 {
		return 0, errors.New("wallet UHRP advertisement expiry is invalid")
	}
	advertSize, err := util.NewReader(fields[4]).ReadVarInt()
	if err != nil || size < 0 || advertSize != uint64(size) {
		return 0, errors.New("wallet UHRP advertisement size is invalid")
	}
	if !containsString(tags, objectTag) {
		return 0, errors.New("wallet UHRP advertisement object tag is missing")
	}
	return expiry, nil
}

func (a *Advertiser) reconcileRevocationActions(ctx context.Context, obj Object, held map[string]struct{}) error {
	include := true
	limit := uint32(wallet.MaxActionsLimit)
	result, err := a.wallet.ListActions(ctx, wallet.ListActionsArgs{
		Labels: revocationLabels(obj), LabelQueryMode: wallet.QueryModeAll,
		IncludeLabels: &include, IncludeInputs: &include, Limit: &limit,
	}, "")
	if err != nil {
		return fmt.Errorf("list UHRP revocation actions: %w", err)
	}
	if result == nil {
		return errors.New("list UHRP revocation actions returned no result")
	}
	for _, action := range result.Actions {
		heldAction := false
		for _, input := range action.Inputs {
			if _, ok := held[input.SourceOutpoint.String()]; ok {
				heldAction = true
				break
			}
		}
		if heldAction {
			continue
		}
		switch action.Status {
		case wallet.ActionStatusUnsigned, wallet.ActionStatusNoSend, wallet.ActionStatusUnprocessed, wallet.ActionStatusNonFinal, wallet.ActionStatus("unfail"):
			aborted, err := a.wallet.AbortAction(ctx, wallet.AbortActionArgs{Reference: []byte(action.Txid.String())}, "")
			if err != nil {
				return fmt.Errorf("abort incomplete UHRP revocation: %w", err)
			}
			if aborted == nil || !aborted.Aborted {
				return errors.New("abort incomplete UHRP revocation returned no result")
			}
		default:
			return fmt.Errorf("UHRP revocation action %s has no durable BEEF", action.Status)
		}
	}
	return nil
}
