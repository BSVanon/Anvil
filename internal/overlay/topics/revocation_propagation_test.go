package topics_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type propagationAdvertiser struct{}

type countingTransport struct{ hits atomic.Int32 }

func (t *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.hits.Add(1)
	return nil, errors.New("propagation request observed")
}

func (propagationAdvertiser) CreateAdvertisements([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}

func (propagationAdvertiser) FindAllAdvertisements(overlay.Protocol) ([]*advertiser.Advertisement, error) {
	return nil, nil
}

func (propagationAdvertiser) RevokeAdvertisements([]*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}

func (propagationAdvertiser) ParseAdvertisement(*script.Script) (*advertiser.Advertisement, error) {
	return nil, nil
}

func advertisementBEEF(t *testing.T, protocol overlay.Protocol, domain, topicOrService string) []byte {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("new private key: %v", err)
	}
	w, err := wallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatalf("new wallet: %v", err)
	}
	lock, err := admintoken.NewOverlayAdminToken(w).Lock(
		context.Background(), protocol, domain, topicOrService,
	)
	if err != nil {
		t.Fatalf("lock advertisement: %v", err)
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 0})
	beef, err := tx.AtomicBEEF(true)
	if err != nil {
		t.Fatalf("encode advertisement: %v", err)
	}
	return beef
}

func shipAdvertisementBEEF(t *testing.T, domain string) []byte {
	t.Helper()
	return advertisementBEEF(t, overlay.ProtocolSHIP, domain, topics.UHRPTopicName)
}

func slapAdvertisementBEEF(t *testing.T, domain string) []byte {
	t.Helper()
	return advertisementBEEF(t, overlay.ProtocolSLAP, domain, "ls_ship")
}

func TestSLAPAdvertisementBEEF(t *testing.T) {
	beef := slapAdvertisementBEEF(t, "http://host.example.test")
	_, tx, _, err := transaction.ParseBeef(beef)
	if err != nil {
		t.Fatalf("parse SLAP advertisement: %v", err)
	}
	if tx == nil || len(tx.Outputs) != 1 {
		t.Fatalf("expected one SLAP advertisement output, got %+v", tx)
	}
	token := admintoken.Decode(tx.Outputs[0].LockingScript)
	if token == nil || token.Protocol != overlay.ProtocolSLAP || token.TopicOrService != "ls_ship" || token.Domain != "http://host.example.test" {
		t.Fatalf("unexpected SLAP token: %+v", token)
	}
}

func TestUHRPEngine_PureRevocationPropagatesToSecondHost(t *testing.T) {
	ctx := context.Background()
	firstHost := newTestEngine(t)
	secondHost := newTestEngine(t)

	mux := http.NewServeMux()
	v3engine.NewHandlers(secondHost).Register(mux, nil)
	secondServer := httptest.NewServer(mux)
	t.Cleanup(secondServer.Close)

	shipBeef := shipAdvertisementBEEF(t, secondServer.URL)
	var slapBeef []byte
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup" {
			http.NotFound(w, r)
			return
		}
		var question lookup.LookupQuestion
		if err := json.NewDecoder(r.Body).Decode(&question); err != nil {
			http.Error(w, "invalid lookup question", http.StatusBadRequest)
			return
		}
		var beef []byte
		switch question.Service {
		case "ls_slap":
			beef = slapBeef
		case "ls_ship":
			beef = shipBeef
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(&lookup.LookupAnswer{
			Type:    lookup.AnswerTypeOutputList,
			Outputs: []*lookup.OutputListItem{{Beef: beef, OutputIndex: 0}},
		})
	}))
	t.Cleanup(tracker.Close)
	slapBeef = slapAdvertisementBEEF(t, tracker.URL)
	firstHost.Advertiser = propagationAdvertiser{}
	firstHost.SLAPTrackers = []string{tracker.URL}

	hash := freshHash32(0x64)
	hashHex := hex.EncodeToString(hash)
	advert := buildFreshBRC26Advert(t, hash, "https://h.example.test/r")
	advertTx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: advert.script, Satoshis: 1000})
	submitUHRPTx(t, firstHost, advertTx)
	submitUHRPTx(t, secondHost, advertTx)

	revocation := transaction.NewTransaction()
	if err := revocation.AddInputFrom(advertTx.TxID().String(), 0, advert.script.String(), 1000, nil); err != nil {
		t.Fatalf("add revoke input: %v", err)
	}
	revocation.Inputs[0].SourceTransaction = advertTx
	payout := script.Script{script.OpTRUE}
	revocation.AddOutput(&transaction.TransactionOutput{LockingScript: &payout, Satoshis: 900})
	unlock, err := advert.pd.Unlock(ctx, advert.proto, "1", advert.party, wallet.SignOutputsAll, false).Sign(revocation, 0)
	if err != nil {
		t.Fatalf("sign revoke input: %v", err)
	}
	revocation.Inputs[0].UnlockingScript = unlock

	beef, err := transaction.NewBeefFromTransaction(revocation)
	if err != nil {
		t.Fatalf("encode revocation: %v", err)
	}
	beefBytes, err := beef.Bytes()
	if err != nil {
		t.Fatalf("serialize revocation: %v", err)
	}
	steak, err := firstHost.Submit(ctx, overlay.TaggedBEEF{
		Beef: beefBytes, Topics: []string{topics.UHRPTopicName},
	}, engine.SubmitModeCurrent, nil)
	if err != nil {
		t.Fatalf("submit revocation: %v", err)
	}
	inst := steak[topics.UHRPTopicName]
	if inst == nil || inst.CoinsToRetain == nil || len(inst.CoinsToRetain) != 0 {
		t.Fatalf("expected propagated pure revocation instructions, got %+v", inst)
	}

	query, err := json.Marshal(topics.UHRPLookupQuery{ContentHash: hashHex})
	if err != nil {
		t.Fatalf("marshal lookup query: %v", err)
	}
	answer, err := secondHost.Lookup(ctx, &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil {
		t.Fatalf("second-host ls_uhrp lookup: %v", err)
	}
	if len(answer.Outputs) != 0 {
		t.Fatalf("second-host ls_uhrp still returned %d revoked adverts", len(answer.Outputs))
	}
}

func TestUHRPEngine_PropagationEligibility(t *testing.T) {
	transport := &countingTransport{}
	previous := http.DefaultClient.Transport
	http.DefaultClient.Transport = transport
	t.Cleanup(func() { http.DefaultClient.Transport = previous })

	noOpHost := newTestEngine(t)
	noOpHost.Advertiser = propagationAdvertiser{}
	noOpHost.SLAPTrackers = []string{"http://tracker.invalid"}
	noOpTx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: &script.Script{script.OpTRUE}, Satoshis: 900,
	})
	noOpBeef, err := transaction.NewBeefFromTransaction(noOpTx)
	if err != nil {
		t.Fatalf("encode topic no-op: %v", err)
	}
	noOpBytes, err := noOpBeef.Bytes()
	if err != nil {
		t.Fatalf("serialize topic no-op: %v", err)
	}
	if _, err := noOpHost.Submit(context.Background(), overlay.TaggedBEEF{
		Beef: noOpBytes, Topics: []string{topics.UHRPTopicName},
	}, engine.SubmitModeCurrent, nil); err != nil {
		t.Fatalf("submit topic no-op: %v", err)
	}
	if got := transport.hits.Load(); got != 0 {
		t.Fatalf("topic no-op unexpectedly attempted propagation %d times", got)
	}

	admitHost := newTestEngine(t)
	admitHost.Advertiser = propagationAdvertiser{}
	admitHost.SLAPTrackers = []string{"http://tracker.invalid"}
	advert := buildFreshBRC26Advert(t, freshHash32(0x28), "https://h.example.test/a")
	admitTx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: advert.script, Satoshis: 1000})
	admitBeef, err := transaction.NewBeefFromTransaction(admitTx)
	if err != nil {
		t.Fatalf("encode admission: %v", err)
	}
	admitBytes, err := admitBeef.Bytes()
	if err != nil {
		t.Fatalf("serialize admission: %v", err)
	}
	if _, err := admitHost.Submit(context.Background(), overlay.TaggedBEEF{
		Beef: admitBytes, Topics: []string{topics.UHRPTopicName},
	}, engine.SubmitModeCurrent, nil); err != nil {
		t.Fatalf("submit admission: %v", err)
	}
	if got := transport.hits.Load(); got == 0 {
		t.Fatal("admitted output did not attempt propagation")
	}
}
