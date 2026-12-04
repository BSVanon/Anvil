package wallet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// walletBalanceBasket is the toolbox's wallet-balance special operation.
// `anvil wallet` reads its exact spendable balance through this basket name
// on the unchanged outputs route; the CLI carries the same literal.
const walletBalanceBasket = "893b7646de0e1c9f741bd6e9169b76a8847ae34adef7bef1e6a285371206d2e8"

func TestOutputsRouteAnswersTheWalletBalanceBasketWithTheChangeSum(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	state.Store(storageAnswerAccepted)
	fundStorageWallet(t, nw)

	recorder := httptest.NewRecorder()
	nw.handleListOutputs(recorder, httptest.NewRequest(http.MethodGet, "/wallet/outputs?basket="+walletBalanceBasket, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var answer struct {
		TotalOutputs uint64            `json:"totalOutputs"`
		Outputs      []json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.TotalOutputs != storageTestFunding || len(answer.Outputs) != 0 {
		t.Fatalf("balance basket = %+v, want totalOutputs %d and no listing", answer, storageTestFunding)
	}
}

// A send with the CLI's fixed description is accepted by the wallet, where a
// description under 5 bytes is refused: the description rule behind the CLI's
// fixed text.
func TestSendRouteNeedsAValidDescription(t *testing.T) {
	address := "1111111111111111111114oLvT2"
	send := func(nw *NodeWallet, description string) *httptest.ResponseRecorder {
		body := `{"to":"` + address + `","satoshis":1000,"description":"` + description + `"}`
		recorder := httptest.NewRecorder()
		nw.handleSend(recorder, httptest.NewRequest(http.MethodPost, "/wallet/send", strings.NewReader(body)))
		return recorder
	}
	nw, state := newStorageBroadcastWallet(t)
	state.Store(storageAnswerAccepted)
	fundStorageWallet(t, nw)
	if got := send(nw, "anvil wallet send"); got.Code != http.StatusOK {
		t.Fatalf("fixed CLI description: code=%d body=%s", got.Code, got.Body.String())
	}
	nw2, state2 := newStorageBroadcastWallet(t)
	state2.Store(storageAnswerAccepted)
	fundStorageWallet(t, nw2)
	if got := send(nw2, "abc"); got.Code == http.StatusOK || !strings.Contains(got.Body.String(), "description") {
		t.Fatalf("short description: code=%d body=%s", got.Code, got.Body.String())
	}
}
