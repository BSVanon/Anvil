package wallet

import (
	"context"
	"errors"
	"strings"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

const legacyScannedPrefix = "scanned:"

// UnfundableBalance is the default-basket value storage calls spendable but
// the toolbox funder cannot select because its UserUTXO index row is absent.
type UnfundableBalance struct {
	Count    uint64 `json:"count"`
	Satoshis uint64 `json:"satoshis"`
}

// defaultOutputStore is the toolbox storage API needed to compare spendable
// default-basket outputs with the funder's UserUTXO index. It deliberately
// The one mutation is the failed-broadcast repair: it can release only a
// legacy row reserved by a transaction storage has already marked failed.
type defaultOutputStore interface {
	SpendableDefaultPage(ctx context.Context, offset, limit int) ([]*entity.Output, error)
	UserUTXOs(ctx context.Context, outputIDs []uint) (map[uint]*entity.UserUTXO, error)
	ReleaseSweepReservation(ctx context.Context, reference []byte, forceAbort bool) (bool, error)
}

type providerDefaultOutputStore struct {
	provider    *storage.Provider
	userID      *int
	identityKey string
}

func (s providerDefaultOutputStore) SpendableDefaultPage(ctx context.Context, offset, limit int) ([]*entity.Output, error) {
	userID := s.userID
	if userID == nil && s.identityKey != "" {
		var err error
		userID, err = providerWalletUserID(ctx, s.provider, s.identityKey)
		if err != nil {
			return nil, err
		}
	}
	if userID == nil {
		return nil, nil
	}
	return s.provider.OutputsEntity().Read().UserID().Equals(*userID).
		BasketName().Equals(wdk.BasketNameForChange).Spendable().Equals(true).
		Paged(limit, offset, false).Find(ctx)
}

func (s providerDefaultOutputStore) UserUTXOs(ctx context.Context, outputIDs []uint) (map[uint]*entity.UserUTXO, error) {
	return readUserUTXOs(ctx, s.provider, outputIDs)
}

func (s providerDefaultOutputStore) ReleaseSweepReservation(ctx context.Context, reference []byte, forceAbort bool) (released bool, err error) {
	userID := s.userID
	if userID == nil && s.identityKey != "" {
		var err error
		userID, err = providerWalletUserID(ctx, s.provider, s.identityKey)
		if err != nil {
			return false, err
		}
	}
	if userID == nil {
		return false, nil
	}
	transactions, err := s.provider.TransactionEntity().Read().UserID().Equals(*userID).
		Reference().Equals(string(reference)).Find(ctx)
	if err != nil {
		return false, err
	}
	if len(transactions) != 1 || transactions[0] == nil {
		return false, nil
	}
	tx := transactions[0]
	outputs, err := s.provider.OutputsEntity().Read().UserID().Equals(*userID).
		BasketName().Equals(wdk.BasketNameForChange).SpentBy().Equals(tx.ID).Find(ctx)
	if err != nil {
		return false, err
	}
	ids := make([]uint, 0, len(outputs))
	for _, output := range outputs {
		if output != nil && output.CustomInstructions != nil && strings.HasPrefix(*output.CustomInstructions, legacyScannedPrefix) {
			ids = append(ids, output.ID)
		}
	}
	indexed, err := readUserUTXOs(ctx, s.provider, ids)
	if err != nil {
		return false, err
	}
	var outputID uint
	for _, id := range ids {
		if indexed[id] == nil {
			if outputID != 0 {
				return false, nil
			}
			outputID = id
		}
	}
	if outputID == 0 {
		return false, nil
	}
	if tx.Status == wdk.TxStatusFailed || tx.Status == wdk.TxStatusAborted {
		return releaseFailedLegacyOutput(ctx, s.provider, *userID, tx.ID, outputID)
	} else if !forceAbort || tx.Status != wdk.TxStatusUnsigned {
		return false, nil
	} else {
		result, err := s.provider.AbortAction(ctx, wdk.AuthID{IdentityKey: s.identityKey, UserID: userID}, wdk.AbortActionArgs{Reference: primitives.Base64String(reference)})
		if err != nil {
			return false, err
		}
		if result == nil || !result.Aborted {
			return false, nil
		}
	}
	rows, err := s.provider.OutputsEntity().Read().ID(outputID).Find(ctx)
	if err != nil {
		return false, err
	}
	return len(rows) == 1 && rows[0] != nil && rows[0].Spendable && rows[0].SpentBy == nil, nil
}

// releaseFailedLegacyOutput is the one storage operation the toolbox v0.192.3
// does not expose: RecreateSpentOutputs is internal, and AbortAction refuses a
// failed transaction. Keep this guarded update local until that API is public.
// It names no physical table and executes through the toolbox's GORM database.
func releaseFailedLegacyOutput(ctx context.Context, provider *storage.Provider, userID int, txID, outputID uint) (bool, error) {
	if provider == nil || provider.Database == nil || provider.Database.DB == nil {
		return false, errors.New("no wallet storage")
	}
	db := provider.Database.DB.WithContext(ctx)
	outputTable := db.NamingStrategy.TableName("Output")
	transactionTable := db.NamingStrategy.TableName("Transaction")
	failedTx := db.Table(transactionTable).Select("id").
		Where("id = ? AND user_id = ? AND status IN ?", txID, userID, []wdk.TxStatus{wdk.TxStatusFailed, wdk.TxStatusAborted})
	result := db.Table(outputTable).
		Where("id = ? AND user_id = ? AND spent_by IN (?)", outputID, userID, failedTx).
		Updates(map[string]any{"spent_by": nil, "spendable": true})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func providerWalletUserID(ctx context.Context, provider *storage.Provider, identityKey string) (*int, error) {
	if provider == nil {
		return nil, errors.New("no wallet storage")
	}
	users, err := provider.UserEntity().Read().IdentityKey().Equals(identityKey).Find(ctx)
	if err != nil {
		return nil, err
	}
	if len(users) > 1 {
		return nil, errors.New("more than one wallet user for the identity key")
	}
	if len(users) == 0 || users[0] == nil {
		return nil, nil
	}
	id := users[0].ID
	return &id, nil
}

// eachDefaultFundability pages every storage-spendable default output and
// reports whether the funder's index contains it. A nil store represents a
// fresh wallet with no user. The caller chooses the page guard: summaries may
// return a lower bound, while scanner classification must fail closed.
func eachDefaultFundability(
	ctx context.Context,
	store defaultOutputStore,
	pageSize, maxPages int,
	visit func(*entity.Output, bool),
) (partial bool, err error) {
	if store == nil {
		return false, nil
	}
	for page := 0; page < maxPages; page++ {
		rows, err := store.SpendableDefaultPage(ctx, page*pageSize, pageSize)
		if err != nil {
			return false, err
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			if row != nil {
				ids = append(ids, row.ID)
			}
		}
		indexed, err := store.UserUTXOs(ctx, ids)
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row != nil {
				_, fundable := indexed[row.ID]
				visit(row, fundable)
			}
		}
		if len(rows) < pageSize {
			return false, nil
		}
	}
	return true, nil
}

func legacyScanned(row *entity.Output, fundable bool) bool {
	return !fundable && row != nil && row.Spendable && row.BasketName != nil &&
		*row.BasketName == wdk.BasketNameForChange && row.CustomInstructions != nil &&
		strings.HasPrefix(*row.CustomInstructions, legacyScannedPrefix)
}

func legacyScannedOutpoints(ctx context.Context, store defaultOutputStore) (map[string]bool, error) {
	rows, err := legacyScannedRows(ctx, store)
	if err != nil {
		return nil, err
	}
	legacy := make(map[string]bool)
	for _, row := range rows {
		legacy[outpointKey(*row.TxID, row.Vout)] = true
	}
	return legacy, nil
}

func legacyScannedRows(ctx context.Context, store defaultOutputStore) ([]*entity.Output, error) {
	var legacy []*entity.Output
	partial, err := eachDefaultFundability(ctx, store, int(basketPageSize), maxBasketPages, func(row *entity.Output, fundable bool) {
		if legacyScanned(row, fundable) && row.SpentBy == nil && row.TxID != nil {
			legacy = append(legacy, row)
		}
	})
	if err != nil {
		return nil, err
	}
	if partial {
		return nil, errBasketTooLarge
	}
	return legacy, nil
}
