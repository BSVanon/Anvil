package gossip_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	sdkoverlay "github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type surfaceOverlayFixture struct {
	handlers    *v3engine.Handlers
	shim        *legacyshim.Shim
	tagged      sdkoverlay.TaggedBEEF
	contentHash string
	lookupBody  []byte
	foreignBody []byte
	arcBody     []byte
}

func newSurfaceOverlayFixture(t *testing.T, headerStore *headers.Store) surfaceOverlayFixture {
	t.Helper()
	overlaytest.SeedFundingBlock(t, headerStore)
	storageDB, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "storage"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storageDB.Close() })
	lookupDB, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "lookup"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lookupDB.Close() })
	engine, err := v3engine.New(&v3engine.Config{
		Storage: anvilstorage.New(storageDB), HeadersStore: headerStore,
		LookupDB: lookupDB, HostingURL: "https://node.invalid",
	})
	if err != nil {
		t.Fatal(err)
	}
	contentHash := "abababababababababababababababababababababababababababababababab"
	tagged := surfaceTaggedBEEF(t, contentHash)
	subject, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	outpoint := &transaction.Outpoint{Txid: *subject.TxID(), Index: 0}
	foreignBody, _ := json.Marshal(gasp.NodeRequest{GraphID: outpoint, Txid: subject.TxID(), OutputIndex: 0})
	lookupBody := []byte(`{"service":"ls_uhrp","query":{"content_hash":"` + contentHash + `"}}`)
	arcTx := overlaytest.FundingTx()
	arcBody, _ := json.Marshal(map[string]any{
		"txid": arcTx.TxID().String(), "merklePath": arcTx.MerklePath.Hex(),
		"blockHeight": arcTx.MerklePath.BlockHeight,
	})
	return surfaceOverlayFixture{
		handlers: v3engine.NewHandlers(engine),
		shim: &legacyshim.Shim{
			Engine: engine, Parsers: legacyshim.BuiltinParsers(), ServiceTopics: legacyshim.BuiltinServiceTopics(),
		},
		tagged: tagged, contentHash: contentHash, lookupBody: lookupBody,
		foreignBody: foreignBody, arcBody: arcBody,
	}
}

func (fixture surfaceOverlayFixture) register(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc) {
	fixture.handlers.Register(mux, wrap)
	fixture.shim.Register(mux, wrap)
}

func surfaceTaggedBEEF(t *testing.T, contentHash string) sdkoverlay.TaggedBEEF {
	t.Helper()
	hashBytes, err := hex.DecodeString(contentHash)
	if err != nil {
		t.Fatal(err)
	}
	scriptBytes := []byte{0x00, 0x6a, byte(len(topics.UHRPProtocolID))}
	scriptBytes = append(scriptBytes, []byte(topics.UHRPProtocolID)...)
	scriptBytes = append(scriptBytes, byte(len(hashBytes)))
	scriptBytes = append(scriptBytes, hashBytes...)
	lockingScript := script.Script(scriptBytes)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lockingScript, Satoshis: 0})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return sdkoverlay.TaggedBEEF{Beef: atomic, Topics: []string{topics.UHRPTopicName}}
}

func seedSurfaceBEEF(t *testing.T, store *spv.ProofStore, beef []byte) string {
	t.Helper()
	txid, err := store.StoreBEEF(beef)
	if err != nil {
		t.Fatal(err)
	}
	return txid
}

type surfaceContentSource map[string]string

func (source surfaceContentSource) FetchRawTx(txid string) (string, error) {
	raw, ok := source[txid]
	if !ok {
		return "", errors.New("unknown transaction")
	}
	return raw, nil
}

func newSurfaceContentSource(t *testing.T) (surfaceContentSource, string, string) {
	t.Helper()
	wallet := ordtracktest.NewWallet(t)
	entryTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/plain", []byte(surfacePayload))})
	entry := entryTx.TxID().String() + "_0"
	directoryTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("ord-fs/json", []byte(`{"index.html":"`+entry+`"}`))})
	directory := directoryTx.TxID().String() + "_0"
	source := surfaceContentSource{
		entryTx.TxID().String():     hex.EncodeToString(entryTx.Bytes()),
		directoryTx.TxID().String(): hex.EncodeToString(directoryTx.Bytes()),
	}
	return source, entry, directory
}

type surfaceProofFetcher struct{}

func (surfaceProofFetcher) FetchBEEF(string) ([]byte, string, error) {
	return nil, "", errors.New("not available")
}

func (surfaceProofFetcher) TxStatus(string) (*spv.TxStatusResult, error) {
	return &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: spv.BEEFSourceCached}, nil
}
