package storage

import (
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

// findWalletAdvertisement treats the wallet basket as the durable record of a
// finalized advert. It returns the farthest-expiring spendable output other
// than the advert currently recorded on the object.
func (a *Advertiser) findWalletAdvertisement(ctx context.Context, obj Object) (walletAdvertisement, bool, error) {
	if a == nil || a.wallet == nil {
		return walletAdvertisement{}, false, errors.New("UHRP advertiser is unavailable")
	}
	includeTags := true
	result, err := a.wallet.ListOutputs(ctx, wallet.ListOutputsArgs{
		Basket:       uhrpAdvertBasket,
		Tags:         []string{"object_identifier_" + hex.EncodeToString([]byte(obj.ID))},
		TagQueryMode: wallet.QueryModeAll,
		Include:      wallet.OutputIncludeEntireTransactions,
		IncludeTags:  &includeTags,
	}, "")
	if err != nil {
		return walletAdvertisement{}, false, fmt.Errorf("list UHRP advertisements: %w", err)
	}
	if result == nil {
		return walletAdvertisement{}, false, errors.New("list UHRP advertisements returned no result")
	}
	var found walletAdvertisement
	for _, output := range result.Outputs {
		if !output.Spendable || output.Outpoint.String() == obj.AdvertOutpoint {
			continue
		}
		advert, err := walletAdvertFromOutput(result.BEEF, output)
		if err != nil {
			return walletAdvertisement{}, false, err
		}
		if found.Outpoint == "" || advert.Expiry > found.Expiry {
			found = advert
		}
	}
	return found, found.Outpoint != "", nil
}

func walletAdvertFromOutput(raw []byte, output wallet.Output) (walletAdvertisement, error) {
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
	if len(parsed.Fields) < 5 {
		return walletAdvertisement{}, fmt.Errorf("wallet UHRP advertisement PushDrop has %d fields", len(parsed.Fields))
	}
	expiry, err := util.NewReader(parsed.Fields[3]).ReadVarInt()
	if err != nil || expiry == 0 || expiry > math.MaxInt64 {
		return walletAdvertisement{}, errors.New("wallet UHRP advertisement expiry is invalid")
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
