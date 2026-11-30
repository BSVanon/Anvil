package txrelay

import (
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

type submitInput struct {
	wire              []byte
	standard          []byte
	txid              string
	resolveDuplicates bool
	parseErr          error
}

func makeSubmitInput(raw []byte) submitInput {
	var in submitInput
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		in.parseErr = fmt.Errorf("parse transaction: %w", err)
		return in
	}
	in.standard = tx.Bytes()
	in.wire = in.standard
	if isExtendedFormat(raw) {
		in.wire, err = tx.EF()
		if err != nil {
			in.parseErr = fmt.Errorf("canonicalize extended transaction: %w", err)
			return in
		}
	}
	in.txid = tx.TxID().String()
	return in
}
