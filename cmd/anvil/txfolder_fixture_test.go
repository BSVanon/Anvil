package main

import "github.com/bsv-blockchain/go-sdk/transaction"

func cliTestTx(tag uint32) []byte {
	tx := transaction.NewTransaction()
	tx.LockTime = tag
	return tx.Bytes()
}
