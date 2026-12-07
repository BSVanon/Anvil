package legacyshim_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type adKeyWallet struct {
	wallet.Interface
	pw *wallet.Wallet
}

func (w adKeyWallet) GetPublicKey(ctx context.Context, a wallet.GetPublicKeyArgs, o string) (*wallet.GetPublicKeyResult, error) {
	return w.pw.GetPublicKey(ctx, a, o)
}

func (w adKeyWallet) CreateSignature(ctx context.Context, a wallet.CreateSignatureArgs, o string) (*wallet.CreateSignatureResult, error) {
	return w.pw.CreateSignature(ctx, a, o)
}

// TestQuery_ShipLookupAnswersTheAdvertAsALegacyOutputList admits a real SHIP
// advertisement and asks POST /overlay/query for ls_ship. The legacy form is
// an output-list whose entry names the advertisement's transaction, its output
// index (vout) and its locking script.
func TestQuery_ShipLookupAnswersTheAdvertAsALegacyOutputList(t *testing.T) {
	shim := newWiredShim(t)
	eng := shim.Engine.(*engine.Engine)
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	pd := pushdrop.PushDrop{Wallet: adKeyWallet{pw: pw}}
	lock, err := pd.Lock(context.Background(),
		[][]byte{[]byte(overlay.ProtocolSHIP), priv.PubKey().Compressed(), []byte("https://host-a.test"), []byte("tm_demo")},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(overlay.ProtocolSHIP.ID())},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatal(err)
	}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	steak, err := eng.Submit(context.Background(), overlay.TaggedBEEF{Beef: atomic, Topics: []string{"tm_ship"}}, engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatal(err)
	}
	if inst := steak["tm_ship"]; inst == nil || len(inst.OutputsToAdmit) != 1 {
		t.Fatalf("advertisement not admitted: %+v", steak)
	}

	mux := http.NewServeMux()
	shim.Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	code, _, raw := legacyPost(t, srv.URL, "/overlay/query", "application/json",
		[]byte(`{"service":"ls_ship","query":{"topics":["tm_demo"]}}`), nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, raw)
	}
	var answer struct {
		Type    string `json:"type"`
		Outputs []struct {
			Txid         string `json:"txid"`
			Vout         int    `json:"vout"`
			Topic        string `json:"topic"`
			OutputScript []byte `json:"outputScript"`
			Satoshis     uint64 `json:"satoshis"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal([]byte(raw), &answer); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, raw)
	}
	if answer.Type != "output-list" || len(answer.Outputs) != 1 {
		t.Fatalf("answer = %s", raw)
	}
	got := answer.Outputs[0]
	if got.Txid != tx.TxID().String() || got.Vout != 0 || got.Satoshis != 1 {
		t.Fatalf("output = %+v, want %s:0 with 1 sat", got, tx.TxID())
	}
	if string(got.OutputScript) != string(lock.Bytes()) {
		t.Fatalf("outputScript does not carry the advertisement's locking script")
	}
}
