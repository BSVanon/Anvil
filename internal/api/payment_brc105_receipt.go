package api

import (
	"bytes"
	"net/http"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func brc105Receipt(txid string, paid int, tx *transaction.Transaction) *X402Receipt {
	nodeOutput := 0
	return &X402Receipt{TxID: txid, Satoshis: paid, outputs: paidOutputs(tx),
		indexed: indexedPaidOutputs(tx), totals: paidTotals(tx),
		nodeCoverage: uint64(paid), nodeOutput: &nodeOutput}
}

type brc105ResponseCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBRC105ResponseCapture() *brc105ResponseCapture {
	return &brc105ResponseCapture{header: make(http.Header)}
}

func (w *brc105ResponseCapture) Header() http.Header { return w.header }

func (w *brc105ResponseCapture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *brc105ResponseCapture) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}
