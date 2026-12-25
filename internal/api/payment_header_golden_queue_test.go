package api

import (
	"encoding/hex"
	"io"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// goldenPaidQueue pays POST /q/{id} on a paid queue with a BRC-105 header
// payment that carries the owner's toll, as TestBRC105QuoteThenSendDelivers
// ExactlyOneMessage does, and records the exchanges and the delivery.
func goldenPaidQueue(t *testing.T) goldenRoute {
	t.Helper()
	payeeHex := testPayeeScript(t)
	payee, err := hex.DecodeString(payeeHex)
	require.NoError(t, err)
	root, err := ec.NewPrivateKey()
	require.NoError(t, err)
	node := newBRC105ToolboxWallet(t, root)
	q := newQueueRigWithIdentity(t, hex.EncodeToString(root.PubKey().Compressed()), node, capbox.Options{TollForbiddenScript: payee})
	gate := NewPaymentGate(PaymentGateConfig{PriceSats: 10, PayeeScriptHex: payeeHex, Wallet: node, DataDir: t.TempDir()})
	t.Cleanup(gate.close)
	q.srv.paymentGate = gate
	_, owner, ownerWallet := newKeyWallet(t)
	item := apiTollItem(1)
	toll := apiDerivedToll(t, owner, item)
	pool, err := q.store.CreatePool(owner)
	require.NoError(t, err)
	_, err = q.store.PublishItems(owner, pool.ID, [][]byte{item})
	require.NoError(t, err)
	mode, tollSats, poolID := capbox.ModePaid, uint64(25), pool.ID
	view, _, err := q.store.Create(owner, capbox.QueueOptions{Mode: &mode, TollSats: &tollSats, TollPoolID: &poolID})
	require.NoError(t, err)
	quote := quoteQueue(t, q, view.ID)
	clientWallet := &brc105BuildingWallet{Interface: ownerWallet, payer: newBRC121Payer(), mode: brc105BuiltValid,
		extra: []paidOut{{script: hex.EncodeToString(toll), sats: 25}}}
	capture := &goldenCapture{base: http.DefaultTransport, path: "/q/" + view.ID}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	resp, err := client.Fetch(t.Context(), q.ts.URL+"/q/"+view.ID, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Body: []byte("golden delivered"),
		Headers: map[string]string{"Content-Type": "text/plain", queueQuoteAuthHeader: quote["quote_id"].(string)},
	})
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	stored, err := q.srv.msgStore.List(owner, capbox.DefaultMessageBox)
	require.NoError(t, err)
	return goldenRoute{Exchanges: capture.seen, Insertions: len(stored),
		Recovery: goldenFileCount(t, gate.brc105.recovery.dir), Results: -1}
}
