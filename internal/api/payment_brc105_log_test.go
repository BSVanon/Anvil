package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

func TestBRC105PaymentInsertionDoesNotLogClientTxID(t *testing.T) {
	capture := testlog.Start(t)
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
	}))

	payer := newBRC121Payer()
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { hs.Close() })
	prev, err := hs.HashAtHeight(0)
	require.NoError(t, err)
	root, err := p2pchainhash.NewHashFromStr(payer.source.TxID().String())
	require.NoError(t, err)
	require.NoError(t, hs.AddHeaders(1, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, root, 0x1d00ffff, 1)}))
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	arc := txrelay.NewARCClient("http://payment-broadcaster.test", "")
	mempool := txrelay.NewMempool()
	broadcaster := txrelay.NewBroadcaster(mempool, arc, slog.Default())
	nw, err := anvilwallet.New(key.Wif(), t.TempDir(), hs, nil, broadcaster, arc, slog.Default())
	require.NoError(t, err)
	t.Cleanup(nw.Close)

	var runs atomic.Int32
	gate, server := newBRC105Harness(t, nw.Wallet(), t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	transport := &brc105CaptureTransport{base: http.DefaultTransport}
	clientWallet := &brc105BuildingWallet{Interface: wallet.NewTestWalletForRandomKey(t), payer: payer}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
	resp := brc105Fetch(t, client, server.URL+"/paid", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.EqualValues(t, 1, runs.Load())
	_, txid := brc105PaymentPrefixAndTxID(t, transport.payment())
	require.True(t, mempool.Has(txid), "client payment must be admitted")
	server.Close()
	gate.close()
	nw.Close()

	testlog.Check(t, (testlog.Sentinels{TxID: txid}).InOutput(capture.Finish()))
}
