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
	outputs, err := a.matchingWalletAdvertisements(ctx, obj, false)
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
// than the advert currently recorded on the object. renewal skips a tagged
// output it cannot read (matchingWalletAdvertisements).
func (a *Advertiser) findWalletAdvertisement(ctx context.Context, obj Object, renewal bool) (walletAdvertisement, bool, error) {
	outputs, err := a.matchingWalletAdvertisements(ctx, obj, renewal)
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

// matchingWalletAdvertisements lists the wallet's spendable adverts for obj.
// A tagged output whose transaction cannot be read is the object's recorded
// current or pending advert when its outpoint says so: the node holds that
// advert's BEEF and uses it. Any other unreadable output makes the lookup
// inconclusive (an error), unless skipUnreadable: a renewal skips it, as
// v3.10.2 did, so a paid renewal is not refused by a row it cannot use
// (the spend of the current advert still decides it).
func (a *Advertiser) matchingWalletAdvertisements(ctx context.Context, obj Object, skipUnreadable bool) ([]walletAdvertisement, error) {
	if a == nil || a.wallet == nil {
		return nil, errors.New("UHRP advertiser is unavailable")
	}
	expected, err := a.advertExpectation(ctx, obj)
	if err != nil {
		return nil, err
	}
	includeTags := true
	result, err := a.wallet.ListOutputs(ctx, wallet.ListOutputsArgs{
		Basket:       UHRPAdvertBasket,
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
		if held, ok := obj.heldAdvert(output.Outpoint.String()); ok && errors.Is(err, errAdvertUndecodable) {
			outputs = append(outputs, held)
			continue
		}
		if errors.Is(err, errAdvertUndecodable) && skipUnreadable {
			continue
		}
		if errors.Is(err, errAdvertUndecodable) {
			// A tagged, spendable output whose transaction cannot be read may
			// be this object's advert: the lookup cannot say it is absent.
			return nil, fmt.Errorf("UHRP advertisement lookup is inconclusive: %w", err)
		}
		if err != nil {
			continue
		}
		outputs = append(outputs, advert)
	}
	if len(outputs) == 0 && !skipUnreadable {
		// A wallet that answers after the context ended may have cut its
		// listing short: an empty reply is not a conclusive miss then. A
		// renewal (skipUnreadable) takes the empty reply as v3.10.2 did and
		// goes on to spend the current advert, so a cancelled paid renewal
		// still records its extension as pending where the spend gets that
		// far.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list UHRP advertisements: %w", err)
		}
	}
	return outputs, nil
}

// heldAdvert is the object's recorded current or pending advert at outpoint,
// with the BEEF the node stored for it. For the current advert, Expiry is the
// object's expiry, which after an unlisted renewal is not the expiry the
// advert carries; no caller reads it for the current outpoint.
func (o Object) heldAdvert(outpoint string) (walletAdvertisement, bool) {
	switch {
	case outpoint == o.AdvertOutpoint && len(o.AdvertBEEF) > 0:
		return walletAdvertisement{Advertisement{Outpoint: outpoint, BEEF: append([]byte(nil), o.AdvertBEEF...)}, o.Expiry}, true
	case outpoint == o.PendingAdvertOutpoint && len(o.PendingAdvertBEEF) > 0:
		return walletAdvertisement{Advertisement{Outpoint: outpoint, BEEF: append([]byte(nil), o.PendingAdvertBEEF...)}, o.PendingAdvertExpiry}, true
	}
	return walletAdvertisement{}, false
}

// errAdvertUndecodable marks a wallet output whose BEEF is absent, does not
// parse, or lacks the output's transaction (errors.Is). It is the lookup's
// inconclusive answer, unlike an advert that decodes but names another
// object, which is a genuine non-match.
var errAdvertUndecodable = errors.New("wallet UHRP advertisement transaction is unreadable")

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
		return walletAdvertisement{}, fmt.Errorf("wallet UHRP advertisement has no BEEF: %w", errAdvertUndecodable)
	}
	beef, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		return walletAdvertisement{}, fmt.Errorf("parse wallet UHRP BEEF: %w: %w", err, errAdvertUndecodable)
	}
	tx := beef.FindTransactionByHash(&output.Outpoint.Txid)
	if tx == nil {
		return walletAdvertisement{}, fmt.Errorf("wallet UHRP advertisement transaction is missing: %w", errAdvertUndecodable)
	}
	if uint64(output.Outpoint.Index) >= uint64(len(tx.Outputs)) {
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
		return walletAdvertisement{}, fmt.Errorf("encode wallet UHRP BEEF: %w: %w", err, errAdvertUndecodable)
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
