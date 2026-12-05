package api

import (
	"bytes"
	"encoding/hex"
	"net/http"
)

func brc105Receipt(txid string, paid int, payees []Payee) *X402Receipt {
	receipt := &X402Receipt{TxID: txid, Satoshis: paid, outputs: make(map[string]uint64), totals: make(map[string]uint64)}
	for _, payee := range payees {
		script, err := hex.DecodeString(payee.LockingScriptHex)
		if err != nil {
			continue
		}
		receipt.outputs[string(script)] = uint64(paid)
		receipt.totals[string(script)] = uint64(paid)
	}
	return receipt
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
