package api

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const channelPaidPath = "/channel-paid-test"

type channelPaidChain struct {
	height uint32
	roots  map[uint32]chainhash.Hash
}

func (c *channelPaidChain) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	want, ok := c.roots[height]
	return ok && want.IsEqual(root), nil
}
func (c *channelPaidChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

type channelPaidProofs struct{ beef []byte }

func (p *channelPaidProofs) FetchBEEF(string) ([]byte, string, error) { return p.beef, "test", nil }
func (p *channelPaidProofs) TxStatus(string) (*spv.TxStatusResult, error) {
	return &spv.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}, nil
}

// channelPaidFixture is a priced server with one active channel (CH2-A).
type channelPaidFixture struct {
	t           *testing.T
	srv         *Server
	service     *channels.Service
	store       *channels.Store
	channelID   string
	payerWallet sdkwallet.Interface
	nodeID      *ec.PublicKey
	opening     channels.OpenRequest
	fundBEEF    []byte
	deposit     *transaction.Transaction
	funder      *ec.PrivateKey
	scripts     [3]*script.Script // channel, payer, node
	served      atomic.Int64
	chain       *channelPaidChain
	proofs      *channelPaidProofs
}

func channelPaidProof(tx *transaction.Transaction, height uint32) {
	yes := true
	id := tx.TxID()
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Offset: 0, Hash: id, Txid: &yes}}})
}

func newChannelPaidFixture(t *testing.T) *channelPaidFixture {
	t.Helper()
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	return newChannelPaidFixtureWith(t, nodeWallet, nodeIdentity)
}

// newChannelPaidFixtureWith builds the fixture on a given node wallet (a real
// node wallet handle in the earnings test).
func newChannelPaidFixtureWith(t *testing.T, nodeWallet sdkwallet.Interface, nodeIdentity string) *channelPaidFixture {
	t.Helper()
	return newChannelLifecycleFixture(t, nodeWallet, nodeIdentity, strings.Repeat("43", 32), 0, channels.StateActive)
}

func newChannelLifecycleFixture(t *testing.T, nodeWallet sdkwallet.Interface, nodeIdentity, channelID string, vout uint32, state string) *channelPaidFixture {
	t.Helper()
	ctx := context.Background()
	_, payerIdentity, payerWallet := newKeyWallet(t)
	nodeID, err := ec.PublicKeyFromString(nodeIdentity)
	if err != nil {
		t.Fatal(err)
	}
	payerKey, nodeKey, err := channels.DeriveKeys(ctx, nodeWallet, channelID, payerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	channelScript, _ := channels.ChannelScript(payerKey.Compressed(), nodeKey.Compressed())
	funder, _ := ec.NewPrivateKey()
	fundingScript, _ := channels.P2PKHScript(funder.PubKey().Compressed())
	funding := transaction.NewTransaction()
	funding.Version = 1
	funding.AddOutput(&transaction.TransactionOutput{Satoshis: 20_000, LockingScript: fundingScript})
	channelPaidProof(funding, 50)
	flag := sighash.AllForkID
	template, err := p2pkh.Unlock(funder, &flag)
	if err != nil {
		t.Fatal(err)
	}
	deposit := transaction.NewTransaction()
	deposit.Version = 1
	deposit.AddInputFromTx(funding, 0, template)
	value, fee, tip := uint64(10_000), uint64(100), uint32(100)
	if vout != 0 {
		value, fee, tip = 11_513, 1_379, 71_803
		for range vout {
			deposit.AddOutput(&transaction.TransactionOutput{Satoshis: 83, LockingScript: fundingScript})
		}
	}
	deposit.AddOutput(&transaction.TransactionOutput{Satoshis: value, LockingScript: channelScript})
	if err := deposit.Sign(); err != nil {
		t.Fatal(err)
	}
	fundBEEF, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	channelPaidProof(deposit, 90)
	proofBEEF, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	store, err := channels.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chain := &channelPaidChain{height: tip, roots: map[uint32]chainhash.Hash{50: *funding.TxID(), 90: *deposit.TxID()}}
	proofs := &channelPaidProofs{beef: proofBEEF}
	service, err := channels.NewService(ctx, channels.Config{
		Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100, MinFeeSatoshis: 10,
	}, store, nodeWallet, chain, proofs)
	if err != nil {
		t.Fatal(err)
	}
	opening := channels.OpenRequest{
		ChannelID: channelID, PayerIdentityKey: payerIdentity, DepositTxID: deposit.TxID().String(),
		DepositVout: vout, DepositValue: value, RefundLockTime: tip + 50, Fee: fee,
	}
	if state != "" {
		if _, err := service.Open(ctx, opening); err != nil {
			t.Fatal(err)
		}
	}
	if state == channels.StateAwaitingConfirmation || state == channels.StateActive {
		if _, err := service.Fund(ctx, channelID, payerIdentity, fundBEEF); err != nil {
			t.Fatal(err)
		}
	}
	if state == channels.StateActive {
		record, err := service.Credit(ctx, channelID)
		if err != nil || record.State != channels.StateActive {
			t.Fatalf("credit = %v, state %q", err, record.State)
		}
	}
	srv := NewServer(withEarnings(t, ServerConfig{
		PaymentSatoshis: 5, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, IdentityPub: nodeIdentity, DataDir: t.TempDir(),
	}))
	t.Cleanup(srv.Close)
	srv.SetChannels(service)
	f := &channelPaidFixture{t: t, srv: srv, service: service, store: store, channelID: channelID, payerWallet: payerWallet, nodeID: nodeID, chain: chain, proofs: proofs}
	payerScript, _ := channels.P2PKHScript(payerKey.Compressed())
	nodeScript, _ := channels.P2PKHScript(nodeKey.Compressed())
	f.opening, f.fundBEEF, f.deposit, f.funder = opening, fundBEEF, deposit, funder
	f.scripts = [3]*script.Script{channelScript, payerScript, nodeScript}
	srv.mux.HandleFunc("GET "+channelPaidPath, srv.openRead(func(w http.ResponseWriter, _ *http.Request) {
		f.served.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	return f
}

// signature is the payer's ALL|FORKID split signature for amount.
func (f *channelPaidFixture) signature(amount uint64) string {
	f.t.Helper()
	record, _ := f.store.Get(f.channelID)
	split, err := channels.BuildSplit(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, amount,
		f.scripts[0], f.scripts[1], f.scripts[2])
	if err != nil {
		f.t.Fatal(err)
	}
	digest, err := channels.SignatureHashFor(split)
	if err != nil {
		f.t.Fatal(err)
	}
	result, err := f.payerWallet.CreateSignature(context.Background(), sdkwallet.CreateSignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID:   sdkwallet.Protocol{SecurityLevel: 2, Protocol: channels.ProtocolName},
			KeyID:        f.channelID,
			Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeOther, Counterparty: f.nodeID},
		},
		HashToDirectlySign: digest,
	}, channels.Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(append(der, byte(channels.SignatureHash)))
}

func (f *channelPaidFixture) request(headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, channelPaidPath, nil)
	req.Host = "node.test"
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

func (f *channelPaidFixture) update(seq, amount uint64, extra map[string]string) *httptest.ResponseRecorder {
	headers := map[string]string{
		headerChannelID: f.channelID, headerChannelSeq: channelNo(seq), headerChannelAmount: channelNo(amount), headerChannelSig: f.signature(amount),
	}
	for name, value := range extra {
		headers[name] = value
	}
	return f.request(headers)
}

func channelNo(v uint64) string { return strconv.FormatUint(v, 10) }

func TestChannelPaidRouteOffersUpdatesAndServesAValidOne(t *testing.T) {
	f := newChannelPaidFixture(t)
	offer := f.request(nil)
	if offer.Code != http.StatusPaymentRequired || offer.Header().Get(headerChannelAccept) != "1" ||
		offer.Header().Get(headerChannelTerms) != "http://node.test/.well-known/bsv-channel/v1/terms" || offer.Header().Get(headerBRC121Sats) != "5" {
		t.Fatalf("402 offer = %d %v", offer.Code, offer.Header())
	}
	paid := f.update(1, 5, nil)
	if paid.Code != http.StatusOK || f.served.Load() != 1 || paid.Header().Get(headerChannelSeq) != "1" || paid.Header().Get(headerChannelBalance) != "9895" {
		t.Fatalf("paid update = %d served=%d headers=%v body=%s", paid.Code, f.served.Load(), paid.Header(), paid.Body.String())
	}
	record, _ := f.store.Get(f.channelID)
	if record.LastSequence != 1 || record.LastAmount != 5 {
		t.Fatalf("record after update = seq %d amount %d", record.LastSequence, record.LastAmount)
	}
	// An identical resend is a replay: 409 stale with the node's state, not served, not debited.
	replay := f.update(1, 5, nil)
	if replay.Code != http.StatusConflict || replay.Header().Get(headerChannelError) != channels.CodeStale ||
		replay.Header().Get(headerChannelSeq) != "1" || replay.Header().Get(headerChannelAmount) != "5" || f.served.Load() != 1 {
		t.Fatalf("replay = %d served=%d headers=%v", replay.Code, f.served.Load(), replay.Header())
	}
	// A debit below the route price is insufficient-payment and not served.
	short := f.update(2, 9, nil)
	if short.Code != http.StatusPaymentRequired || short.Header().Get(headerChannelError) != channels.CodeInsufficientPayment || f.served.Load() != 1 {
		t.Fatalf("short update = %d served=%d headers=%v", short.Code, f.served.Load(), short.Header())
	}
	if record, _ = f.store.Get(f.channelID); record.LastSequence != 1 {
		t.Fatalf("a refused update was recorded: seq %d", record.LastSequence)
	}
}

func TestChannelPaidRouteRefusesDoublePaymentBeforeAnyMethod(t *testing.T) {
	f := newChannelPaidFixture(t)
	for _, other := range []string{HeaderBSVPayment, headerBRC121Beef, HeaderX402Proof} {
		w := f.update(1, 5, map[string]string{other: "AAAA"})
		if w.Code != http.StatusBadRequest || w.Header().Get(headerChannelError) != channels.CodeDoublePayment || f.served.Load() != 0 {
			t.Fatalf("%s with channel headers = %d %v body=%s", other, w.Code, w.Header(), w.Body.String())
		}
	}
	if record, _ := f.store.Get(f.channelID); record.LastSequence != 0 {
		t.Fatal("a double payment was recorded")
	}
}

func TestChannelPaidRouteMalformedHeadersAre400(t *testing.T) {
	f := newChannelPaidFixture(t)
	cases := map[string]map[string]string{
		"missing signature": {headerChannelID: f.channelID, headerChannelSeq: "1", headerChannelAmount: "5"},
		"leading zero":      {headerChannelID: f.channelID, headerChannelSeq: "01", headerChannelAmount: "5", headerChannelSig: "00"},
		"signed amount":     {headerChannelID: f.channelID, headerChannelSeq: "1", headerChannelAmount: "+5", headerChannelSig: "00"},
		"upper-case id":     {headerChannelID: strings.Repeat("AB", 32), headerChannelSeq: "1", headerChannelAmount: "5", headerChannelSig: "00"},
		"odd hex sig":       {headerChannelID: f.channelID, headerChannelSeq: "1", headerChannelAmount: "5", headerChannelSig: "abc"},
	}
	for name, headers := range cases {
		w := f.request(headers)
		if w.Code != http.StatusBadRequest || w.Header().Get(headerChannelError) != channels.CodeMalformed || f.served.Load() != 0 {
			t.Fatalf("%s = %d %v", name, w.Code, w.Header())
		}
	}
}

func TestChannelPaidRoutePreflightExposesChannelHeaders(t *testing.T) {
	f := newChannelPaidFixture(t)
	req := httptest.NewRequest(http.MethodOptions, channelPaidPath, nil)
	req.Header.Set("Origin", "https://app.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	for _, name := range []string{headerChannelAccept, headerChannelTerms, headerChannelSeq, headerChannelAmount, headerChannelBalance, headerChannelError, headerBRC121Sats} {
		if !headerHasToken(w.Header().Get("Access-Control-Expose-Headers"), name) {
			t.Fatalf("preflight does not expose %s: %q", name, w.Header().Get("Access-Control-Expose-Headers"))
		}
	}
	for _, name := range []string{headerChannelID, headerChannelSeq, headerChannelAmount, headerChannelSig} {
		if !headerHasToken(w.Header().Get("Access-Control-Allow-Headers"), name) {
			t.Fatalf("preflight does not allow %s: %q", name, w.Header().Get("Access-Control-Allow-Headers"))
		}
	}
}
