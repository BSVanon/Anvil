package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestDuplicateGroupingUsesProtocolTopicAndURL(t *testing.T) {
	key := wallet.NewTestWallet(t, duplicateTestKey(t))
	locker := admintoken.NewOverlayAdminToken(key)
	parser := &federation.Advertiser{}
	outputs := make([]federation.AdvertisementOutput, 0, 4)
	for index, item := range []struct {
		url   string
		topic string
	}{
		{url: "https://one.example", topic: "tm_alpha"},
		{url: "https://one.example", topic: "tm_alpha"},
		{url: "https://one.example", topic: "tm_beta"},
		{url: "https://two.example", topic: "tm_alpha"},
	} {
		lock, err := locker.Lock(context.Background(), overlay.ProtocolSHIP, item.url, item.topic)
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, federation.AdvertisementOutput{
			Topic: "tm_ship", Outpoint: *reconcileOutpoint(byte(index + 1)), LockingScript: lock,
		})
	}
	adv := reconcileAdvertiser{outputs: map[overlay.Protocol][]federation.AdvertisementOutput{
		overlay.ProtocolSHIP: outputs,
	}, parser: parser}
	_, duplicates, err := currentAdvertisementOutputs(adv, overlay.ProtocolSHIP, "tm_ship")
	if err != nil || duplicates != 1 {
		t.Fatalf("duplicates=%d, err=%v", duplicates, err)
	}
}

func TestPlantedDuplicateOwnAdvertTurnsAdminDoctorRed(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}

	privateKey := duplicateTestKey(t)
	pw := wallet.NewTestWallet(t, privateKey)
	const domain = "https://node.example"
	ship, slap := federation.NewSHIPStorage(db), federation.NewSLAPStorage(db)
	lock, err := admintoken.NewOverlayAdminToken(pw).Lock(context.Background(), overlay.ProtocolSHIP, domain, "tm_alpha")
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(privateKey.PubKey().Compressed())
	for _, satoshis := range []uint64{1, 2} {
		tx := transaction.NewTransaction()
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: satoshis})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		txid := tx.TxID()
		if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_ship", txid, []uint32{0}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
		if err := ship.StoreSHIPRecord(context.Background(), libraryRecordTxid(txid), 0, identity, domain, "tm_alpha"); err != nil {
			t.Fatal(err)
		}
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	adv := federation.NewAdvertiser(pw, domain, ship, slap, store)
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	if err := reconcilePublicAdvertisements(context.Background(), eng, state); err != nil {
		t.Fatal(err)
	}
	if got := state.Snapshot().DuplicateAdverts; got != 1 {
		t.Fatalf("duplicate adverts = %d, want 1", got)
	}

	srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{GoodNeighbour: state.Snapshot}})
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("X-Anvil-Auth", "token")
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, req)
	var response struct {
		Results []doctor.Result `json:"results"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatalf("doctor response=%d %s", recorder.Code, recorder.Body.String())
	}
	for _, result := range response.Results {
		if result.ID == "good_neighbour.outbound" {
			if result.Status != doctor.StatusFail {
				t.Fatalf("good-neighbour doctor status=%s", result.Status)
			}
			return
		}
	}
	t.Fatal("good-neighbour doctor result is absent")
}

func duplicateTestKey(t *testing.T) *ec.PrivateKey {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}
