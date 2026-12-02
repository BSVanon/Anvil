package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

type memberPageManager struct{ outputs []uint32 }

func (m memberPageManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{OutputsToAdmit: m.outputs}, nil
}
func (memberPageManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (memberPageManager) GetDocumentation() string       { return "" }
func (memberPageManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

type memberPageTransport struct{ handler http.Handler }

func (t memberPageTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

func memberPageTransactionCount(count int) (*transaction.Transaction, []uint32) {
	tx := transaction.NewTransaction()
	lock := script.Script{script.OpTRUE}
	outputs := make([]uint32, count)
	for i := range outputs {
		outputs[i] = uint32(i)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: uint64(i + 1), LockingScript: &lock})
	}
	txid := tx.TxID()
	isTxid := true
	tx.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Offset: 0, Hash: txid, Txid: &isTxid}}})
	return tx, outputs
}

func memberPageTransaction() (*transaction.Transaction, []uint32) {
	return memberPageTransactionCount(41)
}

func newMemberPageEngine(t *testing.T, root *transaction.Transaction, outputs []uint32) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	directory, err := anviloverlay.NewDirectory(filepath.Join(t.TempDir(), "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	store := anvilstorage.New(directory.DB())
	if err := store.InitializeProvenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	genesis, err := headerStore.HashAtHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	rootHash := p2pchainhash.Hash(*root.TxID())
	header := wire.NewBlockHeader(1, genesis, &rootHash, 0x1d00ffff, 0)
	if err := headerStore.AddHeaders(1, []*wire.BlockHeader{header}); err != nil {
		t.Fatal(err)
	}
	eng := engine.NewEngine(&engine.Config{
		Storage: store, ChainTracker: headerStore, HostingURL: "https://node.invalid",
		Managers: map[string]engine.TopicManager{memberSyncTestTopic: memberPageManager{outputs: outputs}},
	})
	eng.SyncConfiguration = buildSyncConfiguration(eng, []string{"http://member.invalid"})
	return eng, store
}

func TestMemberPageOverDefaultMessageboxBurstCompletes(t *testing.T) {
	tx, outputs := memberPageTransaction()
	source, _ := newMemberPageEngine(t, tx, outputs)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Submit(provenance.WithIngress(t.Context(), provenance.IngressMember), overlay.TaggedBEEF{Beef: atomic, Topics: []string{memberSyncTestTopic}}, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	targetHex, targetWallet := memberFixWallet(t)
	_, sourceWallet := memberFixWallet(t)
	handlers := v3engine.NewHandlers(source)
	srv := api.NewServer(api.ServerConfig{
		Wallet: sourceWallet, MessageboxRateLimit: 20, MessageboxRateBurst: 40,
		MemberGASP: api.MemberGASPConfig{SyncResponse: http.HandlerFunc(handlers.MemberRequestSyncResponse), ForeignNode: http.HandlerFunc(handlers.MemberRequestForeignGASPNode), AllowedPeers: []string{targetHex}},
	})
	t.Cleanup(srv.Close)
	fetch := authhttp.New(targetWallet, authhttp.WithHttpClientTransport(memberPageTransport{handler: srv.Handler()}))
	target, targetStore := newMemberPageEngine(t, tx, outputs)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, "http://member.invalid", 1, &brc31HTTPClient{fetch: fetch}, &countingSyncClient{}, logger, nil); err != nil {
		t.Fatalf("41-output member page: %v", err)
	}
	got, err := targetStore.FindUTXOsForTopic(t.Context(), memberSyncTestTopic, 0, 100, false)
	if err != nil || len(got) != 41 {
		t.Fatalf("synced outputs = %d, want 41, err=%v", len(got), err)
	}
}
