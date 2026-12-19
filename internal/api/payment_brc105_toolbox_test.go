package api

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
	tooldefs "github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	toolstorage "github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	toolwallet "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type brc105ToolboxServices struct{}

func (*brc105ToolboxServices) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}

func (*brc105ToolboxServices) CurrentHeight(context.Context) (uint32, error) { return 100, nil }

func (*brc105ToolboxServices) ChainHeaderByHeight(context.Context, uint32) (*wdk.ChainBlockHeader, error) {
	return nil, errors.New("chain header is not used by this test")
}

func (*brc105ToolboxServices) PostFromBEEF(context.Context, *transaction.Beef, []string) (wdk.PostFromBeefResult, error) {
	return nil, errors.New("broadcast is not used by this test")
}

func (*brc105ToolboxServices) MerklePath(context.Context, string) (*wdk.MerklePathResult, error) {
	return nil, errors.New("merkle lookup is not used by this test")
}

func (*brc105ToolboxServices) FindChainTipHeader(context.Context) (*wdk.ChainBlockHeader, error) {
	return nil, errors.New("chain tip is not used by this test")
}

func (*brc105ToolboxServices) RawTx(context.Context, string) (wdk.RawTxResult, error) {
	return wdk.RawTxResult{}, errors.New("raw transaction lookup is not used by this test")
}

func (*brc105ToolboxServices) GetBEEF(context.Context, string, []string) (*transaction.Beef, error) {
	return nil, errors.New("BEEF lookup is not used by this test")
}

func (*brc105ToolboxServices) NLockTimeIsFinal(context.Context, any) (bool, error) {
	return true, nil
}

func (*brc105ToolboxServices) GetStatusForTxIDs(context.Context, []string) (*wdk.GetStatusForTxIDsResult, error) {
	return nil, errors.New("transaction status is not used by this test")
}

func newBRC105ToolboxWallet(t *testing.T, root *ec.PrivateKey) *toolwallet.Wallet {
	t.Helper()
	services := &brc105ToolboxServices{}
	db := tooldefs.DefaultDBConfig()
	db.SQLite.ConnectionString = "file:" + root.PubKey().ToDERHex() + "?mode=memory&cache=shared"
	db.MaxOpenConnections = 1
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider, err := toolstorage.NewGORMProvider(tooldefs.NetworkMainnet, services,
		toolstorage.WithDBConfig(db), toolstorage.WithLogger(logger),
		toolstorage.WithBackgroundBroadcasterContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Migrate(t.Context(), "brc105-test", root.PubKey().ToDERHex()); err != nil {
		provider.Stop(t.Context())
		t.Fatal(err)
	}
	node, err := toolwallet.New(tooldefs.NetworkMainnet, root, provider,
		toolwallet.WithServices(services), toolwallet.WithLogger(logger))
	if err != nil {
		provider.Stop(t.Context())
		t.Fatal(err)
	}
	// The wallet's Close does not stop a provider handed to it directly, so
	// the provider is stopped after it, waiting for its background broadcaster.
	t.Cleanup(func() {
		node.Close()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		provider.Stop(stopCtx)
	})
	return node
}

type brc105BuiltOutputMode int

const (
	brc105BuiltValid brc105BuiltOutputMode = iota
	brc105BuiltUnderpaid
	brc105BuiltOverpaid
	brc105BuiltWrongKey
	brc105BuiltValueOnOutputOne
)

type brc105BuildingWallet struct {
	wallet.Interface
	payer *brc121Payer
	mode  brc105BuiltOutputMode
	extra []paidOut
}

func (w *brc105BuildingWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	if len(args.Outputs) != 1 || len(args.Outputs[0].LockingScript) == 0 {
		return nil, errors.New("payment builder needs one requested output")
	}
	requested := args.Outputs[0]
	locking := bsvscript.Script(requested.LockingScript)
	sats := requested.Satoshis
	if w.mode == brc105BuiltUnderpaid {
		sats--
	}
	if w.mode == brc105BuiltOverpaid {
		sats++
	}
	if w.mode == brc105BuiltWrongKey {
		wrong, _ := ec.NewPrivateKey()
		addr, _ := bsvscript.NewAddressFromPublicKey(wrong.PubKey(), true)
		lock, _ := p2pkh.Lock(addr)
		locking = *lock
	}
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: w.payer.source.TxID(), SourceTxOutIndex: uint32(w.payer.next),
		SequenceNumber: 0xffffffff, SourceTransaction: w.payer.source,
	})
	w.payer.next++
	if w.mode == brc105BuiltValueOnOutputOne {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: requested.Satoshis, LockingScript: &locking})
	} else {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: &locking})
	}
	for _, output := range w.extra {
		raw, err := hex.DecodeString(output.script)
		if err != nil {
			return nil, err
		}
		extraLock := bsvscript.Script(raw)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.sats, LockingScript: &extraLock})
	}
	unlock, _ := p2pkh.Unlock(w.payer.funding, nil)
	tx.Inputs[0].UnlockingScriptTemplate = unlock
	if err := tx.Sign(); err != nil {
		return nil, err
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	raw, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		return nil, err
	}
	return &wallet.CreateActionResult{Tx: raw}, nil
}

func TestBRC105RealToolboxWalletProvesPaymentOutput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     brc105BuiltOutputMode
		wantCode int
	}{
		{name: "derived output accepted", mode: brc105BuiltValid, wantCode: http.StatusOK},
		{name: "underpayment refused", mode: brc105BuiltUnderpaid, wantCode: http.StatusBadRequest},
		{name: "wrong key refused", mode: brc105BuiltWrongKey, wantCode: http.StatusBadRequest},
		{name: "value on output one refused", mode: brc105BuiltValueOnOutputOne, wantCode: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := ec.NewPrivateKey()
			node := newBRC105ToolboxWallet(t, root)
			var runs atomic.Int32
			gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
			defer gate.close()
			defer server.Close()
			clientBase := wallet.NewTestWalletForRandomKey(t)
			client := &brc105BuildingWallet{Interface: clientBase, payer: newBRC121Payer(), mode: tc.mode}
			resp := brc105Fetch(t, authhttp.New(client, authhttp.WithoutLogging()), server.URL+"/paid", nil)
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantCode)
			}
			wantRuns := int32(0)
			if tc.wantCode == http.StatusOK {
				wantRuns = 1
			}
			if runs.Load() != wantRuns {
				t.Fatalf("handler runs = %d, want %d", runs.Load(), wantRuns)
			}
			if tc.wantCode == http.StatusOK {
				listed, err := node.ListOutputs(t.Context(), wallet.ListOutputsArgs{Basket: anvilwallet.EarningsBasket}, "earnings-test")
				if err != nil {
					t.Fatal(err)
				}
				if listed.TotalOutputs != 1 || len(listed.Outputs) != 1 {
					t.Fatalf("earnings outputs = %+v, want one", listed)
				}
				spendable, err := node.ListOutputs(t.Context(), wallet.ListOutputsArgs{Basket: "default"}, "earnings-test")
				if err != nil {
					t.Fatal(err)
				}
				if spendable.TotalOutputs != 0 {
					t.Fatalf("default outputs = %d, received payment escaped earnings", spendable.TotalOutputs)
				}
			}
		})
	}
}

func TestBRC105RealToolboxReplaySurvivesRestart(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	clientBase := wallet.NewTestWalletForRandomKey(t)
	clientWallet := &brc105BuildingWallet{Interface: clientBase, payer: newBRC121Payer(), mode: brc105BuiltValid}
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	dir := t.TempDir()
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, dir, &runs)
	resp := brc105Fetch(t, client, server.URL+"/paid", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial payment status = %d", resp.StatusCode)
	}
	payment := capture.payment()
	server.Close()
	gate.close()

	restartedGate, restartedServer := newBRC105Harness(t, node, dir, &runs)
	defer restartedGate.close()
	defer restartedServer.Close()
	restartedClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
	replay := brc105Fetch(t, restartedClient, restartedServer.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if replay.StatusCode != http.StatusBadRequest && replay.StatusCode != http.StatusConflict {
		t.Fatalf("restart replay status = %d", replay.StatusCode)
	}
	if runs.Load() != 1 {
		t.Fatalf("handler runs after replay = %d", runs.Load())
	}
}

type brc105HoldPaymentTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	hold    bool
	payment string
}

func (c *brc105HoldPaymentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if payment := r.Header.Get(HeaderBSVPayment); payment != "" {
		c.mu.Lock()
		c.payment = payment
		hold := c.hold
		c.mu.Unlock()
		if hold {
			return &http.Response{
				StatusCode: http.StatusTeapot, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader("held")), Request: r,
			}, nil
		}
	}
	return c.base.RoundTrip(r)
}

func (c *brc105HoldPaymentTransport) takePayment() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.payment
}

func TestBRC105CheapRoutePrefixMustPayDearRoutePrice(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, EndpointPrices: map[string]int{"/cheap": 5, "/dear": 10},
		PayeeScriptHex: testPayeeScript(t), Wallet: node, DataDir: t.TempDir(),
	})
	defer gate.close()
	authMW := middleware.NewAuth(node,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	var runs atomic.Int32
	server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(gate.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		runs.Add(1)
		w.WriteHeader(http.StatusOK)
	}))))
	defer server.Close()
	clientBase := wallet.NewTestWalletForRandomKey(t)
	clientWallet := &brc105BuildingWallet{Interface: clientBase, payer: newBRC121Payer(), mode: brc105BuiltValid}
	transport := &brc105HoldPaymentTransport{base: http.DefaultTransport, hold: true}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
	_, _ = client.Fetch(t.Context(), server.URL+"/cheap", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	payment := transport.takePayment()
	if payment == "" {
		t.Fatal("cheap route produced no payment")
	}
	dearClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
	dear := brc105Fetch(t, dearClient, server.URL+"/dear", map[string]string{HeaderBSVPayment: payment})
	if dear.StatusCode != http.StatusBadRequest || runs.Load() != 0 {
		t.Fatalf("cheap payment on dear route: status=%d handler=%d", dear.StatusCode, runs.Load())
	}
}
