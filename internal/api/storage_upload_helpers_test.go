package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anviloverlaystorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

type storageActionWallet struct {
	sdkwallet.Interface
	t                     *testing.T
	mu                    sync.Mutex
	pending               *storagePendingAction
	outputs               map[string]storageWalletOutput
	failCreate            atomic.Bool
	dropCreateResult      atomic.Bool
	malformedCreateResult atomic.Bool
	dropSignResult        atomic.Bool
	createCalls           atomic.Int64
	signCalls             atomic.Int64
	listCalls             atomic.Int64
}

type storagePendingAction struct {
	tx     *transaction.Transaction
	output sdkwallet.CreateActionOutput
}

type storageWalletOutput struct {
	output sdkwallet.Output
	basket string
	beef   []byte
}

func (w *storageActionWallet) CreateAction(_ context.Context, args sdkwallet.CreateActionArgs, _ string) (*sdkwallet.CreateActionResult, error) {
	w.createCalls.Add(1)
	if w.failCreate.Load() {
		return nil, errors.New("wallet action refused")
	}
	if len(args.Outputs) != 1 {
		return nil, errors.New("test wallet expects one output")
	}
	locking := script.NewFromBytes(args.Outputs[0].LockingScript)
	output := &transaction.TransactionOutput{LockingScript: locking, Satoshis: args.Outputs[0].Satoshis}
	if len(args.Inputs) == 0 {
		tx := overlaytest.SpendingTx(w.t, output)
		body, err := testTransactionBEEF(tx)
		if err != nil {
			return nil, err
		}
		w.mu.Lock()
		w.storeOutputLocked(args.Outputs[0], tx, body)
		w.mu.Unlock()
		if w.dropCreateResult.Load() {
			return nil, nil
		}
		if w.malformedCreateResult.Load() {
			return &sdkwallet.CreateActionResult{Tx: []byte{0x01}}, nil
		}
		return &sdkwallet.CreateActionResult{Tx: body, Txid: *tx.TxID()}, nil
	}
	inputs, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		txid := input.Outpoint.Txid
		tx.AddInput(&transaction.TransactionInput{
			SourceTXID: &txid, SourceTxOutIndex: input.Outpoint.Index,
			SourceTransaction: inputs.FindTransactionByHash(&txid),
			SequenceNumber:    transaction.DefaultSequenceNumber,
		})
	}
	tx.AddOutput(output)
	body, err := testTransactionBEEF(tx)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.pending = &storagePendingAction{tx: tx, output: args.Outputs[0]}
	w.mu.Unlock()
	return &sdkwallet.CreateActionResult{SignableTransaction: &sdkwallet.SignableTransaction{
		Tx: body, Reference: []byte("storage-renewal"),
	}}, nil
}

func (w *storageActionWallet) SignAction(_ context.Context, args sdkwallet.SignActionArgs, _ string) (*sdkwallet.SignActionResult, error) {
	w.signCalls.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		return nil, errors.New("no pending storage action")
	}
	for index, spend := range args.Spends {
		if int(index) >= len(w.pending.tx.Inputs) {
			return nil, errors.New("storage action input is missing")
		}
		unlocking := script.Script(spend.UnlockingScript)
		w.pending.tx.Inputs[index].UnlockingScript = &unlocking
	}
	body, err := testTransactionBEEF(w.pending.tx)
	if err != nil {
		return nil, err
	}
	for _, input := range w.pending.tx.Inputs {
		if input.SourceTXID != nil {
			delete(w.outputs, transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}.String())
		}
	}
	txid := *w.pending.tx.TxID()
	w.storeOutputLocked(w.pending.output, w.pending.tx, body)
	w.pending = nil
	if w.dropSignResult.Load() {
		return nil, nil
	}
	return &sdkwallet.SignActionResult{Tx: body, Txid: txid}, nil
}

func (w *storageActionWallet) ListOutputs(ctx context.Context, args sdkwallet.ListOutputsArgs, originator string) (*sdkwallet.ListOutputsResult, error) {
	w.listCalls.Add(1)
	if args.Basket != "uhrp advertisements" {
		return w.Interface.ListOutputs(ctx, args, originator)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	result := &sdkwallet.ListOutputsResult{}
	for _, stored := range w.outputs {
		if stored.basket != args.Basket || !storageTagsMatch(stored.output.Tags, args.Tags, args.TagQueryMode) {
			continue
		}
		output := stored.output
		if args.IncludeTags == nil || !*args.IncludeTags {
			output.Tags = nil
		}
		result.Outputs = append(result.Outputs, output)
		result.TotalOutputs++
		if args.Include == sdkwallet.OutputIncludeEntireTransactions {
			result.BEEF = append([]byte(nil), stored.beef...)
		}
	}
	return result, nil
}

func (w *storageActionWallet) storeOutputLocked(action sdkwallet.CreateActionOutput, tx *transaction.Transaction, beef []byte) {
	if w.outputs == nil {
		w.outputs = make(map[string]storageWalletOutput)
	}
	index := 0
	for i, output := range tx.Outputs {
		if output.LockingScript != nil && bytes.Equal(output.LockingScript.Bytes(), action.LockingScript) {
			index = i
			break
		}
	}
	outpoint := transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(index)} // #nosec G115 -- transaction output indexes fit uint32.
	w.outputs[outpoint.String()] = storageWalletOutput{
		basket: action.Basket,
		beef:   append([]byte(nil), beef...),
		output: sdkwallet.Output{
			Satoshis: action.Satoshis, LockingScript: append([]byte(nil), action.LockingScript...),
			Spendable: true, Tags: append([]string(nil), action.Tags...), Outpoint: outpoint,
		},
	}
}

func storageTagsMatch(have, want []string, mode sdkwallet.QueryMode) bool {
	if len(want) == 0 {
		return true
	}
	matches := 0
	for _, query := range want {
		for _, tag := range have {
			if tag == query {
				matches++
				break
			}
		}
	}
	if mode == sdkwallet.QueryModeAny {
		return matches > 0
	}
	return matches == len(want)
}

func testTransactionBEEF(tx *transaction.Transaction) ([]byte, error) {
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	return beef.Bytes()
}

func newStorageOverlayEngine(t *testing.T) *engine.Engine {
	t.Helper()
	root := t.TempDir()
	storageDB, err := leveldb.OpenFile(filepath.Join(root, "storage-ldb"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storageDB.Close() })
	lookupDB, err := leveldb.OpenFile(filepath.Join(root, "lookup-ldb"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lookupDB.Close() })
	headersStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headersStore.Close() })
	overlaytest.SeedFundingBlock(t, headersStore)
	eng, err := v3engine.New(&v3engine.Config{
		Storage: anviloverlaystorage.New(storageDB), HeadersStore: headersStore,
		LookupDB: lookupDB, HostingURL: "https://storage.invalid",
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

type storageUploadFixture struct {
	srv      *Server
	store    *filestorage.Store
	clock    *storageTestClock
	eng      *engine.Engine
	client   *http.Client
	operator sdkwallet.Interface
	wallet   *storageActionWallet
	nodeHex  string
	opHex    string
	mu       sync.Mutex
	steaks   []overlay.Steak
}

func newStorageUploadFixture(t *testing.T) *storageUploadFixture {
	return newStorageUploadFixtureConfigured(t, nil, nil)
}

func newStorageUploadFixtureWithSubmit(t *testing.T, wrap func(filestorage.SubmitAdvert) filestorage.SubmitAdvert) *storageUploadFixture {
	return newStorageUploadFixtureConfigured(t, wrap, nil)
}

func newStorageUploadFixtureConfigured(t *testing.T, wrap func(filestorage.SubmitAdvert) filestorage.SubmitAdvert, mutate func(*filestorage.Options)) *storageUploadFixture {
	t.Helper()
	_, nodeHex, baseWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	eng := newStorageOverlayEngine(t)
	wallet := &storageActionWallet{Interface: baseWallet, t: t}
	fixture := &storageUploadFixture{eng: eng, operator: operatorWallet, wallet: wallet, nodeHex: nodeHex, opHex: operatorHex}
	submit := filestorage.SubmitAdvert(func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		steak, err := eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		if err == nil {
			fixture.mu.Lock()
			fixture.steaks = append(fixture.steaks, steak)
			fixture.mu.Unlock()
		}
		return err
	})
	if wrap != nil {
		submit = wrap(submit)
	}
	srv := NewServer(ServerConfig{
		Wallet: wallet, IdentityPub: nodeHex, PublicURL: "https://storage.invalid",
		Admin:         AdminConfig{OperatorKeys: []string{operatorHex}, Mode: "standard"},
		StorageSubmit: submit,
	})
	t.Cleanup(srv.Close)
	store, clock := newStorageTestStore(t, mutate)
	srv.SetStorage(store, store.Options())
	fixture.srv, fixture.store, fixture.clock = srv, store, clock
	fixture.client = &http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}}
	return fixture
}
