package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type unavailableContentSource struct{}

func (unavailableContentSource) FetchRawTx(string) (string, error) {
	return "", errors.New("unavailable")
}

func TestProtectedIngressCannotPopulatePublicTransactionSources(t *testing.T) {
	envelopeTx := auditTransaction(1)
	relayTx := auditTransaction(2)
	gaspTx := auditTransaction(3)

	envStore, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer envStore.Close()
	classKey, _ := ec.NewPrivateKey()
	classID := hex.EncodeToString(classKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{Store: envStore, Classes: []PeerClass{{
		Name: "private", Peers: []string{classID}, ReceiveTopics: []string{"topic:"},
		RatePerSec: 1_000_000, RateBurst: 100,
	}}})
	env := &envelope.Envelope{
		Type: "data", Topic: "topic:protected", Payload: hex.EncodeToString(envelopeTx.Bytes()),
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	env.Sign(classKey)
	rawEnvelope, _ := env.Marshal()
	if err := manager.onData(classID, rawEnvelope); err != nil {
		t.Fatal(err)
	}
	if got := envStore.OriginFor(env).Floor; got != envelope.EgressMembersOnly {
		t.Fatalf("private-class ingress floor = %v", got)
	}

	relayPool := NewTxRelayMempool(txrelay.NewMempool())
	relayManager := NewManager(ManagerConfig{TxMempool: relayPool, Classes: []PeerClass{{
		Name: "private", Peers: []string{classID}, ReceiveTopics: []string{"topic:"},
		RatePerSec: 1_000_000, RateBurst: 100,
	}}})
	relayBody, _ := json.Marshal(TxResponsePayload{TxID: relayTx.TxID().String(), RawHex: hex.EncodeToString(relayTx.Bytes())})
	if err := relayManager.onTxResponse(classID, relayBody); err != nil {
		t.Fatal(err)
	}
	if _, floor, ok := relayPool.GetWithFloor(relayTx.TxID().String()); !ok || floor != envelope.EgressMembersOnly {
		t.Fatalf("mesh transaction stored=(%t, %v), want protected", ok, floor)
	}

	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	overlayStore := anvilstorage.New(db)
	beef, err := transaction.NewBeefFromTransaction(gaspTx)
	if err != nil {
		t.Fatal(err)
	}
	if err := overlayStore.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_test", gaspTx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	topic := "tm_test"
	outpoint := &transaction.Outpoint{Txid: *gaspTx.TxID(), Index: 0}
	if output, err := overlayStore.FindOutput(context.Background(), outpoint, &topic, nil, true); err != nil || output.Beef == nil {
		t.Fatalf("protected GASP BEEF was not stored: output=%+v err=%v", output, err)
	}
	if _, err := overlayStore.FindOutput(provenance.WithRequester(context.Background(), provenance.RequesterPublic), outpoint, &topic, nil, true); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("public GASP read error = %v, want not found", err)
	}

	folder := txsource.NewFolderSource(t.TempDir(), 1<<20, nil)
	contentServer := content.NewServer("", unavailableContentSource{}, nil, nil)
	contentServer.SetTxFolder(folder)
	providers, err := txsource.NewProviders([]string{txsource.BananaBlocks}, txsource.URLOverrides{BananaBlocks: "http://127.0.0.1:1"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	fetcher := spv.NewProofFetcher(nil, slog.Default())
	fetcher.SetTxFolder(folder)
	fetcher.SetProviders(providers)

	for _, txid := range []string{envelopeTx.TxID().String(), relayTx.TxID().String(), gaspTx.TxID().String()} {
		if _, err := folder.FetchRawTx(txid); err == nil {
			t.Fatalf("protected transaction %s reached tx_folder", txid)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		request := httptest.NewRequest(http.MethodGet, "/content/"+txid+"_0", nil).WithContext(ctx)
		request.SetPathValue("origin", txid+"_0")
		for attempt := 0; attempt < 2; attempt++ {
			response := httptest.NewRecorder()
			contentServer.ServeContent(response, request)
			if response.Code != http.StatusBadGateway {
				t.Fatalf("protected transaction %s content attempt %d status = %d", txid, attempt, response.Code)
			}
		}
		if _, _, err := fetcher.FetchBEEF(txid); err == nil {
			t.Fatalf("SPV folder provider fetched protected transaction %s", txid)
		}
	}
}

func auditTransaction(value uint64) *transaction.Transaction {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: value, LockingScript: script.NewFromBytes([]byte{0x51})})
	return tx
}
