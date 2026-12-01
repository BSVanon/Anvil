package txsource

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

var (
	errFolderWriteTooLarge = errors.New("txsource: folder transaction exceeds its size limit")
	errFolderWriteInvalid  = errors.New("txsource: bytes are not exactly one standard transaction")
)

// verifyFolderWriteBytes is the writer's single byte-validation boundary for
// both incoming bytes and an existing target opened through a no-follow fd.
func verifyFolderWriteBytes(raw []byte, txid string, maxBytes int64) error {
	if int64(len(raw)) > maxBytes {
		return errFolderWriteTooLarge
	}
	if err := verifyBytes(raw, txid); err != nil {
		return err
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", errFolderWriteInvalid, err)
	}
	if !bytes.Equal(tx.Bytes(), raw) {
		return errFolderWriteInvalid
	}
	return nil
}
