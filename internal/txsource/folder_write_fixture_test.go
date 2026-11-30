package txsource

import "github.com/bsv-blockchain/go-sdk/transaction"

func writerTestTx(tag uint32) []byte {
	tx := transaction.NewTransaction()
	tx.LockTime = tag
	return tx.Bytes()
}
