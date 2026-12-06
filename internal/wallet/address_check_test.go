package wallet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

func TestHandleSendRejectsChecksumInvalidAddressBeforeSelectingUTXO(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	state.Store(storageAnswerAccepted)
	fundStorageWallet(t, nw)
	provider := nw.storage.(*storage.Provider)
	before, err := provider.OutputsEntity().Read().Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	body := `{"to":"1B1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa","satoshis":1000,"description":"checksum test"}`
	recorder := httptest.NewRecorder()
	nw.handleSend(recorder, httptest.NewRequest(http.MethodPost, "/wallet/send", strings.NewReader(body)))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "address checksum does not match") {
		t.Fatalf("response: code=%d body=%s", recorder.Code, recorder.Body.String())
	}

	after, err := provider.OutputsEntity().Read().Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("checksum rejection changed the wallet UTXO record")
	}
	outgoing, err := provider.TransactionEntity().Read().IsOutgoing().Equals(true).Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(outgoing) != 0 {
		t.Fatalf("checksum rejection created %d outgoing transactions", len(outgoing))
	}
}

func TestHandleSendRejectsTestnetAddress(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	body := `{"to":"mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn","satoshis":1000,"description":"network test"}`
	recorder := httptest.NewRecorder()
	nw.handleSend(recorder, httptest.NewRequest(http.MethodPost, "/wallet/send", strings.NewReader(body)))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "not a mainnet") {
		t.Fatalf("response: code=%d body=%s", recorder.Code, recorder.Body.String())
	}
}
