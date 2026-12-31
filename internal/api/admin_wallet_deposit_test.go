package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

const depositTestSats = 100_000
const depositTestToken = "operator-token"

type adminDepositFixture struct {
	server   *Server
	wallet   sdk.Interface
	operator sdk.Interface
	args     sdk.InternalizeActionArgs
	txid     string
	walks    atomic.Int32
	probes   atomic.Int32
}

func newAdminDepositFixture(t *testing.T, outcome string) *adminDepositFixture {
	t.Helper()
	return newAdminDepositFixtureWithStatusProbe(t, outcome, false, "")
}

func newAdminDepositFixtureWithStatusProbe(t *testing.T, outcome string, alreadyKnown bool, probeStatus string) *adminDepositFixture {
	t.Helper()
	nw, hs := brc105NodeWalletWithHeaders(t)
	return adminDepositWalletFixture(t, nw, hs, outcome, alreadyKnown, probeStatus)
}

func adminDepositWalletFixture(t *testing.T, nw *anvilwallet.NodeWallet, hs *headers.Store, outcome string, alreadyKnown bool, probeStatus string) *adminDepositFixture {
	t.Helper()
	f := &adminDepositFixture{wallet: nw.Wallet()}
	_, operatorHex, operatorWallet := newKeyWallet(t)
	f.operator = operatorWallet
	identity, err := f.wallet.GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	require.NoError(t, err)
	f.args, f.txid = adminDepositPayment(t, hs, f.wallet)
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			f.probes.Add(1)
			if probeStatus == "" {
				return nil, context.DeadlineExceeded
			}
			body, err := json.Marshal(txrelay.ARCResponse{Status: probeStatus, TxID: f.txid, BlockHeight: 1})
			require.NoError(t, err)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
		f.walks.Add(1)
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		tx, err := transaction.NewTransactionFromBytes(raw)
		require.NoError(t, err)
		require.Equal(t, f.txid, tx.TxID().String())
		require.NotNil(t, tx.Inputs[0].SourceTxOutput())
		require.EqualValues(t, 0, f.balance(t))
		if outcome == "" {
			return nil, errors.New("private provider unavailable")
		}
		body, err := json.Marshal(txrelay.ARCResponse{Status: outcome, TxID: f.txid, AlreadyKnown: alreadyKnown})
		require.NoError(t, err)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)),
		}, nil
	}))
	arc := txrelay.NewARCClient("http://deposit-provider.test", "")
	f.server = NewServer(ServerConfig{
		Wallet: f.wallet, HeaderStore: hs, IdentityPub: identity.PublicKey.ToDERHex(), AuthToken: depositTestToken,
		Earnings: EarningsServerConfig{Depositor: nw}, Admin: AdminConfig{
			OperatorKeys: []string{operatorHex},
			Doctor:       doctor.Inputs{Configured: true, ConfigLoaded: true, WalletConfigured: true},
		},
		Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), arc, quietLog),
	})
	t.Cleanup(f.server.Close)
	return f
}

func adminDepositPayment(t *testing.T, hs *headers.Store, wallet sdk.Interface) (sdk.InternalizeActionArgs, string) {
	t.Helper()
	return adminDepositPaymentAt(t, hs, wallet, []byte("api-prefix"), []byte("api-suffix"), 0, depositTestSats)
}

func adminDepositPaymentAt(t *testing.T, hs *headers.Store, wallet sdk.Interface, prefix, suffix []byte, vout uint32, satoshis uint64) (sdk.InternalizeActionArgs, string) {
	t.Helper()
	sender, senderPublic := sdk.AnyoneKey()
	address, err := script.NewAddressFromPublicKey(senderPublic, true)
	require.NoError(t, err)
	parentLock, err := p2pkh.Lock(address)
	require.NoError(t, err)
	parent := transaction.NewTransaction()
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: satoshis + 5_000, LockingScript: parentLock})
	yes := true
	parent.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{
		{Offset: 0, Hash: parent.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &yes},
	}})
	root, err := parent.MerklePath.ComputeRoot(parent.TxID())
	require.NoError(t, err)
	merkleRoot, err := chainhash.NewHashFromStr(root.String())
	require.NoError(t, err)
	prev, err := hs.HashAtHeight(0)
	require.NoError(t, err)
	require.NoError(t, hs.AddHeaders(1, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, merkleRoot, 0x1d00ffff, 1)}))

	recipient, err := wallet.GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	require.NoError(t, err)
	lock, err := brc29.LockForCounterparty(sender, brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}, recipient.PublicKey)
	require.NoError(t, err)
	unlock, err := p2pkh.Unlock(sender, nil)
	require.NoError(t, err)
	payment := transaction.NewTransaction()
	payment.AddInputFromTx(parent, 0, unlock)
	for i := uint32(0); i < vout; i++ {
		payment.AddOutput(&transaction.TransactionOutput{Satoshis: 137, LockingScript: parentLock})
	}
	payment.AddOutput(&transaction.TransactionOutput{Satoshis: satoshis, LockingScript: lock})
	payment.AddOutput(&transaction.TransactionOutput{Satoshis: 4_000, LockingScript: parentLock})
	require.NoError(t, payment.Sign())
	beef, err := payment.AtomicBEEF(false)
	require.NoError(t, err)
	return sdk.InternalizeActionArgs{
		Tx: beef, Outputs: []sdk.InternalizeOutput{{
			OutputIndex: vout, Protocol: sdk.InternalizeProtocolWalletPayment, PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: senderPublic,
			},
		}},
	}, payment.TxID().String()
}

func (f *adminDepositFixture) balance(t *testing.T) uint64 {
	t.Helper()
	sats, err := anvilwallet.BasketSatoshis(t.Context(), f.wallet, "default", "anvil")
	require.NoError(t, err)
	return sats
}

func (f *adminDepositFixture) deposit(t *testing.T, args sdk.InternalizeActionArgs) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(args)
	require.NoError(t, err)
	return tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, string(body))
}

func TestAdminWalletDepositCreditsDefaultAndReplays(t *testing.T) {
	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	first := f.deposit(t, f.args)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	expected, err := json.Marshal(anvilwallet.DepositResult{
		TxID: f.txid, Satoshis: depositTestSats, DefaultBalance: depositTestSats,
	})
	require.NoError(t, err)
	require.JSONEq(t, string(expected), first.Body.String())
	replay := f.deposit(t, f.args)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, first.Body.String(), replay.Body.String())
	require.EqualValues(t, depositTestSats, f.balance(t))

	mutated := f.args
	mutated.Outputs = append([]sdk.InternalizeOutput(nil), f.args.Outputs...)
	payment := *mutated.Outputs[0].PaymentRemittance
	payment.DerivationSuffix = []byte("changed suffix")
	mutated.Outputs[0].PaymentRemittance = &payment
	assertDepositCode(t, f.deposit(t, mutated), http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
	mutated.Outputs[0].PaymentRemittance = f.args.Outputs[0].PaymentRemittance
	mutated.Outputs[0].OutputIndex = 1
	assertDepositCode(t, f.deposit(t, mutated), http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
	require.EqualValues(t, 1, f.walks.Load())
}

func TestAdminWalletDepositValidation(t *testing.T) {
	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	basket := f.args
	basket.Outputs = []sdk.InternalizeOutput{{
		Protocol: sdk.InternalizeProtocolBasketInsertion, InsertionRemittance: &sdk.BasketInsertion{Basket: "default"},
	}}
	assertDepositCode(t, f.deposit(t, basket), http.StatusBadRequest, "ERR_DEPOSIT_NOT_PAYMENT")

	payment := *f.args.Outputs[0].PaymentRemittance
	payment.DerivationSuffix = []byte("wrong")
	wrong := f.args
	wrong.Outputs = []sdk.InternalizeOutput{{Protocol: sdk.InternalizeProtocolWalletPayment, PaymentRemittance: &payment}}
	assertDepositCode(t, f.deposit(t, wrong), http.StatusUnprocessableEntity, "ERR_DEPOSIT_NOT_TO_NODE")

	unowned := f.args
	otherOutput := f.args.Outputs[0]
	otherOutput.OutputIndex = 1
	unowned.Outputs = []sdk.InternalizeOutput{f.args.Outputs[0], otherOutput}
	assertDepositCode(t, f.deposit(t, unowned), http.StatusUnprocessableEntity, "ERR_DEPOSIT_NOT_TO_NODE")

	invalid := f.args
	beef, subject, err := transaction.NewBeefFromAtomicBytes(f.args.Tx)
	require.NoError(t, err)
	require.Len(t, beef.BUMPs, 1)
	beef.BUMPs[0].BlockHeight++
	invalid.Tx, err = beef.AtomicBytes(subject)
	require.NoError(t, err)
	assertDepositCode(t, f.deposit(t, invalid), http.StatusUnprocessableEntity, "ERR_DEPOSIT_SPV_INVALID")

	over := `{"tx":[` + strings.Repeat("255,", maxWalletDepositTx) + `255]}`
	assertDepositCode(t, tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, over),
		http.StatusRequestEntityTooLarge, "ERR_DEPOSIT_TOO_LARGE")
	require.Zero(t, f.walks.Load())
	require.Zero(t, f.balance(t))
}

func TestAdminWalletDepositRequiresNetworkAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, code string
		status              int
	}{
		{"double spend", "DOUBLE_SPEND_ATTEMPTED", "ERR_DEPOSIT_REJECTED", http.StatusUnprocessableEntity},
		{"refusal", "REJECTED", "ERR_DEPOSIT_REJECTED", http.StatusUnprocessableEntity},
		{"unknown", "", "ERR_DEPOSIT_UNAVAILABLE", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdminDepositFixture(t, tc.outcome)
			assertDepositCode(t, f.deposit(t, f.args), tc.status, tc.code)
			require.Positive(t, f.walks.Load())
			require.Zero(t, f.balance(t))
		})
	}
}

func TestAdminWalletDepositOperatorAuth(t *testing.T) {
	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	header := map[string]string{"Content-Type": "application/json"}
	noAuth := tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, "", "{}")
	require.Equal(t, http.StatusUnauthorized, noAuth.Code)
	_, _, outsider := newKeyWallet(t)
	status, _ := directAdminFetch(t, directAdminClient(outsider, f.server), http.MethodPost, adminWalletDepositPath, f.args, header)
	require.Equal(t, http.StatusForbidden, status)
	require.Zero(t, f.walks.Load())
	status, body := directAdminFetch(t, directAdminClient(f.operator, f.server), http.MethodPost, adminWalletDepositPath, f.args, header)
	require.Equal(t, http.StatusOK, status, body)
	token := f.deposit(t, f.args)
	require.Equal(t, http.StatusOK, token.Code, token.Body.String())
	require.Equal(t, body, token.Body.String())
	require.EqualValues(t, 1, f.walks.Load())

	preflight := httptest.NewRequest(http.MethodOptions, adminWalletDepositPath, nil)
	preflight.Header.Set("Origin", "https://operator.example")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPost)
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, preflight)
	require.Less(t, w.Code, 300)
	require.Contains(t, w.Header().Get("Access-Control-Allow-Methods"), "POST")
}

func TestAdminWalletDepositUnavailableAndWireLimit(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: depositTestToken})
	t.Cleanup(srv.Close)
	answer := tokenAdminRequest(srv, http.MethodPost, adminWalletDepositPath, depositTestToken, "{}")
	assertDepositCode(t, answer, http.StatusServiceUnavailable, "wallet unavailable")

	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	request := httptest.NewRequest(http.MethodPost, adminWalletDepositPath, strings.NewReader("{}"))
	request.Header.Set("X-BSV-Auth-Version", "0.1")
	request.ContentLength = MaxWalletDepositBody + 1
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, request)
	assertDepositCode(t, response, http.StatusRequestEntityTooLarge, "ERR_DEPOSIT_TOO_LARGE")
	require.Zero(t, f.walks.Load())
}

func TestAdminWalletDepositDoctorBalance(t *testing.T) {
	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	balance := func() any {
		rec := tokenAdminRequest(f.server, http.MethodGet, "/admin/doctor", depositTestToken, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var report struct {
			Results []doctor.Result `json:"results"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		for _, row := range report.Results {
			if row.ID == "wallet.balance" {
				return row.Fields["satoshis"]
			}
		}
		t.Fatal("doctor omitted wallet.balance")
		return nil
	}
	require.EqualValues(t, 0, balance())
	deposit := f.deposit(t, f.args)
	require.Equal(t, http.StatusOK, deposit.Code, deposit.Body.String())
	require.EqualValues(t, depositTestSats, balance())
}

func assertDepositCode(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"`+code+`"}`, rec.Body.String())
}
