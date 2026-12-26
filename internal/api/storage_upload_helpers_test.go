package api

import (
	"context"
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
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

type storageActionWallet struct {
	sdkwallet.Interface
	t                      *testing.T
	mu                     sync.Mutex
	pending                *storagePendingAction
	outputs                map[string]storageWalletOutput
	actions                map[string]*storageWalletAction
	failCreate             atomic.Bool
	failCreateOnce         atomic.Bool
	dropCreateResult       atomic.Bool
	failAfterCreate        atomic.Bool // the mint saves its output, then fails building its result
	malformedCreateResult  atomic.Bool
	dropSignResult         atomic.Bool
	failListAfterSign      atomic.Bool
	failNextList           atomic.Bool
	createCalls            atomic.Int64
	signCalls              atomic.Int64
	listCalls              atomic.Int64
	listActionCalls        atomic.Int64
	abortCalls             atomic.Int64
	abortNodeCalls         atomic.Int64
	networkCalls           atomic.Int64
	sendWithCalls          atomic.Int64
	revocationCreateNoSend atomic.Bool
	revocationSignNoSend   atomic.Bool
	lastRevocationLabels   []string
	internalizedSats       []uint64 // every BRC-105 payment the node wallet accepted
	afterInternalize       func()   // test hook, set under mu: runs after a payment is recorded, before the paid callback
	mintGate               atomic.Pointer[storageMintGate]
	listOverride           atomic.Pointer[storageListOverride]
}

// storageListOverride is a test hook that answers an advert-basket listing in
// place of the wallet's own.
type storageListOverride func(ctx context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error)

// storageMintGate is a test hook run with the caller's context before the
// wallet makes an advert's first transaction; an error it returns is the
// wallet's answer.
type storageMintGate func(context.Context) error

type storagePendingAction struct {
	tx        *transaction.Transaction
	output    *sdkwallet.CreateActionOutput
	key       string
	reference []byte
	labels    []string
	inputs    []sdkwallet.ActionInput
}

type storageWalletAction struct {
	action    sdkwallet.Action
	reference []byte
	removed   map[string]storageWalletOutput
}

type storageWalletOutput struct {
	output sdkwallet.Output
	basket string
	beef   []byte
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
	return newStorageUploadFixtureWithServer(t, wrap, mutate, nil)
}

// newStorageUploadFixtureWithServer also lets configure change the server
// config before the server is built (a paid fixture sets its payment gate).
func newStorageUploadFixtureWithServer(t *testing.T, wrap func(filestorage.SubmitAdvert) filestorage.SubmitAdvert, mutate func(*filestorage.Options), configure func(*ServerConfig)) *storageUploadFixture {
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
	cfg := ServerConfig{
		Wallet: wallet, IdentityPub: nodeHex, PublicURL: "https://storage.invalid",
		Admin:         AdminConfig{OperatorKeys: []string{operatorHex}, Mode: "standard"},
		StorageSubmit: submit,
	}
	if configure != nil {
		configure(&cfg)
	}
	srv := NewServer(cfg)
	t.Cleanup(srv.Close)
	store, clock := newStorageTestStore(t, mutate)
	srv.SetStorage(store, store.Options())
	fixture.srv, fixture.store, fixture.clock = srv, store, clock
	fixture.client = &http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}}
	return fixture
}
