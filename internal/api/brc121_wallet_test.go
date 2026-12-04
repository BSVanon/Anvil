package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// realBRC121Node is a payment gate taking BRC-121 into a real node wallet,
// built as the node builds it (wallet.New in a data directory, its header
// store, proof store and broadcaster), with a mock ARC behind both.
type realBRC121Node struct {
	pg         *PaymentGate
	nw         *anvilwallet.NodeWallet
	arc        *brc121ARC
	payer      *brc121Payer
	server     *ec.PublicKey
	walletDir  string
	paymentDir string
	directDir  string
}

func newRealBRC121Node(t *testing.T) *realBRC121Node {
	t.Helper()
	payer := newBRC121Payer()
	hs := brc121HeaderStore(t, payer.source)
	ps, err := spv.NewProofStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	arc, _ := newBRC121Stub()
	client := usePaymentTransport(t, func(request *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		answer, err := arc.send(request.Context(), raw)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(answer)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), client, slog.Default())
	key, _ := ec.NewPrivateKey()
	walletDir, paymentDir := t.TempDir(), t.TempDir()
	nw, err := anvilwallet.New(key.Wif(), walletDir, hs, ps, broadcaster, client, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t),
		ARCClient: client, HeaderTip: hs.Tip})
	if err := pg.enableBRC121(nw.Wallet(), spv.NewValidator(hs), paymentDir, slog.Default()); err != nil {
		t.Fatal(err)
	}
	pg.brc121.submit = func(ctx context.Context, p *brc121Payment, sweep bool) (*txrelay.ARCResponse, error) {
		return submitBRC121With(ctx, p, sweep, arc.send)
	}
	t.Cleanup(pg.closeBRC121)
	server, err := ec.PublicKeyFromString(pg.brc121.server)
	if err != nil || !server.IsEqual(key.PubKey()) {
		t.Fatalf("x-bsv-server must be the node wallet's identity key, got %q (%v)", pg.brc121.server, err)
	}
	return &realBRC121Node{
		pg: pg, nw: nw, arc: arc, payer: payer, server: server,
		walletDir: walletDir, paymentDir: paymentDir,
	}
}

func (n *realBRC121Node) serve(h map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, brc121Path, nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	n.pg.Middleware(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })(w, req)
	return w
}

// spendable lists the change basket's outputs paying txid.
func (n *realBRC121Node) spendable(t *testing.T, txid string) []sdk.Output {
	t.Helper()
	res, err := n.nw.Wallet().ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: anvilwallet.EarningsBasket}, "earnings-test")
	if err != nil {
		t.Fatal(err)
	}
	var outs []sdk.Output
	for _, o := range res.Outputs {
		if o.Outpoint.Txid.String() == txid {
			outs = append(outs, o)
		}
	}
	return outs
}

// TestBRC121RealWalletRecordsSpendablePayment: with the node's own wallet, a
// BRC-121 payment is recorded and listed in the change basket as spendable,
// its transaction reaches "broadcasted" once the wallet's background broadcast
// admits it locally and announces it to the mesh, and the wallet then spends it: it signs a transaction taking
// that output as its input, which go-sdk's interpreter verifies.
func TestBRC121RealWalletRecordsSpendablePayment(t *testing.T) {
	n := newRealBRC121Node(t)
	h := n.payer.pay(t, n.server, 100, time.Now(), brc121Pay{})
	w := n.serve(h)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(h[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	assertPaymentHasOneP2PKHOutput(t, p.tx)
	txid := p.txid.String()
	outs := n.spendable(t, txid)
	if len(outs) != 1 || !outs[0].Spendable || outs[0].Satoshis != 100 || outs[0].Outpoint.Index != 0 {
		t.Fatalf("want the 100-sat output isolated in the earnings basket, got %+v", outs)
	}

	// The wallet's background broadcaster takes the transaction to BroadcastRaw,
	// which admits it to the local mempool and announces it to mesh peers.
	deadline := time.Now().Add(10 * time.Second)
	status := ""
	for time.Now().Before(deadline) {
		res, err := n.nw.Wallet().(brc121Wallet).ListTransactions(context.Background(), wdk.ListTransactionsArgs{TxIDs: []string{txid}, Limit: 1}, "anvil")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Transactions) == 1 {
			status = string(res.Transactions[0].Status)
			if status == "broadcasted" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("payment status after the background broadcast: %q", status)
	if status != "broadcasted" {
		t.Fatalf("the payment status did not reach broadcasted: %q", status)
	}

	// An ordinary action cannot fund itself from the earnings basket.
	dest, _ := ec.NewPrivateKey()
	addr, _ := bsvscript.NewAddressFromPublicKey(dest.PubKey(), true)
	lock, _ := p2pkh.Lock(addr)
	noSend, noRandom := true, false
	_, err := n.nw.Wallet().CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "ordinary action",
		Outputs:     []sdk.CreateActionOutput{{LockingScript: *lock, Satoshis: 50, OutputDescription: "ordinary output"}},
		Options:     &sdk.CreateActionOptions{NoSend: &noSend, RandomizeOutputs: &noRandom},
	}, "ordinary-action")
	if err == nil {
		t.Fatal("ordinary action spent an isolated earnings payment")
	}

	// Explicit withdrawal spends that one earnings output, and its unlocking
	// script verifies against the exact payment output.
	withdrawn, err := n.nw.Withdraw(context.Background(), anvilwallet.WithdrawRequest{Address: addr.AddressString})
	if err != nil {
		t.Fatalf("withdraw isolated earnings payment: %v", err)
	}
	n.arc.mu.Lock()
	bodies := append([][]byte(nil), n.arc.bodies...)
	n.arc.mu.Unlock()
	var spend *transaction.Transaction
	for _, raw := range bodies {
		candidate, parseErr := transaction.NewTransactionFromBytes(raw)
		if parseErr == nil && candidate.TxID().String() == withdrawn.TxID {
			spend = candidate
			break
		}
	}
	if spend == nil || len(spend.Inputs) != 1 || spend.Inputs[0].SourceTXID == nil ||
		spend.Inputs[0].SourceTXID.String() != txid || spend.Inputs[0].SourceTxOutIndex != p.vout {
		t.Fatalf("withdrawal does not take only payment %s:%d", txid, p.vout)
	}
	if len(spend.Outputs) != 1 || spend.Outputs[0].LockingScript == nil || !spend.Outputs[0].LockingScript.IsP2PKH() {
		t.Fatalf("withdrawal carries change, a marker, or a non-P2PKH output: %+v", spend.Outputs)
	}
	if err := runNonceScripts(spend, 0, p.tx.Outputs[p.vout]); err != nil {
		t.Fatalf("withdrawal unlocking script does not verify against payment output: %v", err)
	}
	assertTreeOmitsPublicKey(t, n.paymentDir, n.payer.identity.PubKey())
	assertTreeOmitsPublicKey(t, n.walletDir, n.payer.identity.PubKey())

	// Presented again to a fresh replay record, as after a restart, the
	// payment is refused by the wallet's own record, before ARC.
	calls := n.arc.calls.Load()
	n.pg.replays = newPaymentReplaySet(time.Hour, 16, time.Now)
	again := n.serve(h)
	if again.Code != http.StatusPaymentRequired || codeOf(t, again) != codeBRC121Replayed || n.arc.calls.Load() != calls {
		t.Fatalf("a recorded payment presented again: want 402 %s before ARC, got %d %s", codeBRC121Replayed, again.Code, again.Body.String())
	}
}

func TestBRC121RecordsStickyAcceptanceBeforeInternalize(t *testing.T) {
	n := newRealBRC121Node(t)
	n.pg.brc121.beforeRecord = func() error {
		// The request-time submission was accepted. If the wallet's duplicate
		// background post reaches this later refusal, sticky acceptance failed.
		n.arc.answer("REJECTED", 0)
		return nil
	}
	h := n.payer.pay(t, n.server, 100, time.Now(), brc121Pay{})
	w := n.serve(h)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(h[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	txid := p.txid.String()
	deadline := time.Now().Add(3 * time.Second)
	status := ""
	for time.Now().Before(deadline) {
		res, err := n.nw.Wallet().(brc121Wallet).ListTransactions(
			context.Background(), wdk.ListTransactionsArgs{TxIDs: []string{txid}, Limit: 1}, "anvil",
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Transactions) == 1 {
			status = string(res.Transactions[0].Status)
			if status == "broadcasted" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status != "broadcasted" {
		t.Fatalf("sticky accepted payment status=%q, want broadcasted", status)
	}
	if calls := n.arc.calls.Load(); calls != 1 {
		t.Fatalf("ARC calls=%d, want only the accepted request-time submission", calls)
	}
}
