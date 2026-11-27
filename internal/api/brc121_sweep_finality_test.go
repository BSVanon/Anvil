package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

func TestBRC121SweepVerifiesEveryMinedProofBeforeRecording(t *testing.T) {
	tests := []struct {
		name      string
		proofKind string
		recorded  bool
	}{
		{"no proof", "none", false},
		{"malformed proof", "malformed", false},
		{"wrong height", "height", false},
		{"wrong root", "root", false},
		{"valid proof", "valid", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newBRC121Fix(t, 100)
			f.pg.brc121.beforeRecord = func() error { return errors.New("keep for sweep") }
			headers := f.payment(t, 100, brc121Pay{})
			if w := f.serve(brc121Path, "10.0.0.1:1", headers); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("initial payment was not kept: %d %s", w.Code, w.Body.String())
			}

			payment := &brc121Payment{}
			if err := payment.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
				t.Fatal(err)
			}
			resp, header := sweepMinedResponse(t, &payment.txid, tc.proofKind)
			f.pg.headerTip = func() uint32 { return resp.BlockHeight }
			f.pg.headerAtHeight = func(uint32) ([]byte, error) { return header, nil }
			f.pg.brc121.beforeRecord = nil
			f.pg.brc121.submit = func(context.Context, *brc121Payment, bool) (*txrelay.ARCResponse, error) {
				return resp, nil
			}

			f.now = f.now.Add(2 * time.Minute)
			f.pg.sweepBRC121(context.Background())
			kept := f.pg.brc121.journal.has(payment.txid.String())
			internalizes, held := f.wallet.recorded()
			if tc.recorded {
				if kept || internalizes != 1 || held != 1 {
					t.Fatalf("valid proof not recorded: kept=%v internalizes=%d held=%d", kept, internalizes, held)
				}
			} else if !kept || internalizes != 0 || held != 0 {
				t.Fatalf("unverified MINED answer changed journal/wallet: kept=%v internalizes=%d held=%d", kept, internalizes, held)
			}
		})
	}
}

func sweepMinedResponse(t *testing.T, txid *chainhash.Hash, proofKind string) (*txrelay.ARCResponse, []byte) {
	t.Helper()
	const height = uint32(2)
	isTxID := true
	pathHeight := height
	if proofKind == "height" {
		pathHeight++
	}
	path := transaction.NewMerklePath(pathHeight, [][]*transaction.PathElement{{{Offset: 0, Hash: txid, Txid: &isTxID}}})
	root := p2pchainhash.Hash(*txid)
	if proofKind == "root" {
		other := chainhash.DoubleHashH([]byte("wrong sweep root"))
		root = p2pchainhash.Hash(other)
	}
	prev := p2pchainhash.Hash{}
	header := wire.NewBlockHeader(1, &prev, &root, 0x1d00ffff, 1)
	var raw bytes.Buffer
	if err := header.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	resp := &txrelay.ARCResponse{
		TxID: txid.String(), Status: "MINED", BlockHeight: height,
		BlockHash: header.BlockHash().String(), MerklePath: path.Hex(),
	}
	switch proofKind {
	case "none":
		resp.MerklePath = ""
	case "malformed":
		resp.MerklePath = "not-a-proof"
	}
	return resp, raw.Bytes()
}
