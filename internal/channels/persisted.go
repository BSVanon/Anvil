package channels

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func validatePersistedDeposit(raw []byte, record *Record) error {
	normalized, err := beefnorm.Parse(raw)
	if err != nil || normalized == nil || normalized.Format != transaction.ATOMIC_BEEF || normalized.Subject == nil || normalized.Tx == nil {
		return fmt.Errorf("parse stored Atomic BEEF: %w", err)
	}
	if normalized.Subject.String() != record.DepositTxID || normalized.Tx.TxID().String() != record.DepositTxID {
		return fmt.Errorf("stored BEEF subject differs from deposit")
	}
	if err := normalized.Unbacked(); err != nil {
		return fmt.Errorf("stored BEEF ancestry: %w", err)
	}
	if err := validateDeposit(normalized.Tx, record, false); err != nil {
		return fmt.Errorf("stored BEEF deposit: %w", err)
	}
	return nil
}
