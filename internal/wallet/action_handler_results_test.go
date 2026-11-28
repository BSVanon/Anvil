package wallet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func actionHandlerOutput() sdk.CreateActionOutput {
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	return sdk.CreateActionOutput{
		LockingScript: []byte(*lock), Satoshis: 1000, OutputDescription: "handler result test",
	}
}

func waitForDelayedAction(t *testing.T, nw *NodeWallet, recorder *httptest.ResponseRecorder) {
	t.Helper()
	var response struct {
		TxID string `json:"txid"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.TxID == "" {
		t.Fatalf("decode delayed txid: %v body=%s", err, recorder.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if storageTransactionStatus(t, nw, response.TxID) == wdk.TxStatusUnproven {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("delayed transaction %s did not finish", response.TxID)
}

func assertActionSendStatus(t *testing.T, recorder *httptest.ResponseRecorder, key, want string) {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var results []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body[key], &results); err != nil {
		t.Fatalf("decode %s from %s: %v", key, recorder.Body.String(), err)
	}
	if len(results) == 0 || results[0].Status != want {
		t.Fatalf("%s status=%+v, want %q: %s", key, results, want, recorder.Body.String())
	}
}

func TestCreateActionHandlerPreservesDelayedDefaultAndFailedResults(t *testing.T) {
	t.Run("default delayed returns sending", func(t *testing.T) {
		nw, state := newStorageBroadcastWallet(t)
		fundStorageWallet(t, nw)
		state.Store(storageAnswerAccepted)
		body, _ := json.Marshal(sdk.CreateActionArgs{
			Description: "delayed handler test", Outputs: []sdk.CreateActionOutput{actionHandlerOutput()},
		})
		recorder := httptest.NewRecorder()
		nw.handleCreateAction(recorder, httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(string(body))))
		if recorder.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", recorder.Code, recorder.Body.String())
		}
		assertActionSendStatus(t, recorder, "sendWithResults", "sending")
		waitForDelayedAction(t, nw, recorder)
	})

	t.Run("explicit synchronous returns failed result", func(t *testing.T) {
		nw, state := newStorageBroadcastWallet(t)
		fundStorageWallet(t, nw)
		state.Store(storageAnswerRefused)
		acceptDelayed := false
		body, _ := json.Marshal(sdk.CreateActionArgs{
			Description: "synchronous handler test", Outputs: []sdk.CreateActionOutput{actionHandlerOutput()},
			Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
		})
		recorder := httptest.NewRecorder()
		nw.handleCreateAction(recorder, httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(string(body))))
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("code=%d body=%s", recorder.Code, recorder.Body.String())
		}
		assertActionSendStatus(t, recorder, "sendWithResults", "failed")
	})
}

func TestSignActionHandlerPreservesDelayedDefaultResult(t *testing.T) {
	nw, state := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	state.Store(storageAnswerAccepted)
	signAndProcess := false
	created, err := nw.inner.CreateAction(context.Background(), sdk.CreateActionArgs{
		Description: "sign handler setup", Outputs: []sdk.CreateActionOutput{actionHandlerOutput()},
		Options: &sdk.CreateActionOptions{SignAndProcess: &signAndProcess},
	}, "anvil")
	if err != nil || created.SignableTransaction == nil {
		t.Fatalf("create signable transaction: result=%+v error=%v", created, err)
	}
	body, _ := json.Marshal(sdk.SignActionArgs{Reference: created.SignableTransaction.Reference})
	recorder := httptest.NewRecorder()
	nw.handleSignAction(recorder, httptest.NewRequest(http.MethodPost, "/wallet/sign-action", strings.NewReader(string(body))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", recorder.Code, recorder.Body.String())
	}
	assertActionSendStatus(t, recorder, "sendWithResults", "sending")
	waitForDelayedAction(t, nw, recorder)
}
