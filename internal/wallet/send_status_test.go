package wallet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	toolboxerrors "github.com/bsv-blockchain/go-wallet-toolbox/pkg/errors"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestWalletSendReportsBroadcasterStatus(t *testing.T) {
	tests := []struct {
		name       string
		answer     int32
		wantCode   int
		wantStatus string
	}{
		{name: "accepted", answer: storageAnswerAccepted, wantCode: http.StatusOK, wantStatus: "accepted"},
		{name: "ambiguous", answer: storageAnswerAmbiguous, wantCode: http.StatusOK, wantStatus: "sending"},
		{name: "refused", answer: storageAnswerRefused, wantCode: http.StatusUnprocessableEntity, wantStatus: "failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			nw, state := newStorageBroadcastWallet(t)
			fundStorageWallet(t, nw)
			state.Store(test.answer)
			destination, err := ec.NewPrivateKey()
			if err != nil {
				t.Fatal(err)
			}
			address, err := script.NewAddressFromPublicKey(destination.PubKey(), true)
			if err != nil {
				t.Fatal(err)
			}
			body := `{"to":"` + address.AddressString + `","satoshis":1000,"description":"status test"}`
			req := httptest.NewRequest(http.MethodPost, "/wallet/send", strings.NewReader(body))
			recorder := httptest.NewRecorder()
			nw.handleSend(recorder, req)
			if recorder.Code != test.wantCode {
				t.Fatalf("status code=%d, want %d: %s", recorder.Code, test.wantCode, recorder.Body.String())
			}
			var response map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response["status"] != test.wantStatus {
				t.Fatalf("response status=%v, want %q: %s", response["status"], test.wantStatus, recorder.Body.String())
			}
			if test.wantStatus == "failed" {
				detail, _ := response["error"].(string)
				if !strings.Contains(detail, "no funds were spent") || !strings.Contains(detail, "inputs were released") {
					t.Fatalf("refusal error does not explain fund state: %q", detail)
				}
			}
		})
	}
}

func TestSDKSendStatusRequiresMatchingTransaction(t *testing.T) {
	var target, other chainhash.Hash
	target[0] = 1
	other[0] = 2
	tests := []struct {
		name    string
		results []sdk.SendWithResult
		want    sdk.ActionResultStatus
	}{
		{name: "empty results", want: sdk.ActionResultStatusSending},
		{name: "unrelated unproven", results: []sdk.SendWithResult{{Txid: other, Status: sdk.ActionResultStatusUnproven}}, want: sdk.ActionResultStatusSending},
		{name: "matching unproven", results: []sdk.SendWithResult{{Txid: target, Status: sdk.ActionResultStatusUnproven}}, want: sdk.ActionResultStatusUnproven},
		{name: "matching sending", results: []sdk.SendWithResult{{Txid: target, Status: sdk.ActionResultStatusSending}}, want: sdk.ActionResultStatusSending},
		{name: "matching failed", results: []sdk.SendWithResult{{Txid: target, Status: sdk.ActionResultStatusFailed}}, want: sdk.ActionResultStatusFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sdkSendStatus(target, test.results); got != test.want {
				t.Fatalf("status=%q, want %q", got, test.want)
			}
		})
	}
}

func TestErrorSendOutcomeRequiresOneDistinctTransaction(t *testing.T) {
	const target = "0100000000000000000000000000000000000000000000000000000000000000"
	const other = "0200000000000000000000000000000000000000000000000000000000000000"
	tests := []struct {
		name    string
		results []wdk.SendWithResult
		want    sdk.ActionResultStatus
		wantOK  bool
	}{
		{name: "empty results"},
		{name: "unproven", results: []wdk.SendWithResult{{TxID: target, Status: wdk.SendWithResultStatusUnproven}}, want: sdk.ActionResultStatusUnproven, wantOK: true},
		{name: "sending", results: []wdk.SendWithResult{{TxID: target, Status: wdk.SendWithResultStatusSending}}, want: sdk.ActionResultStatusSending, wantOK: true},
		{name: "failed", results: []wdk.SendWithResult{{TxID: target, Status: wdk.SendWithResultStatusFailed}}, want: sdk.ActionResultStatusFailed, wantOK: true},
		{name: "two distinct txids", results: []wdk.SendWithResult{
			{TxID: target, Status: wdk.SendWithResultStatusUnproven},
			{TxID: other, Status: wdk.SendWithResultStatusFailed},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outcome, ok := errorSendOutcome(toolboxerrors.NewProcessActionError(test.results, nil))
			if ok != test.wantOK {
				t.Fatalf("handled=%v, want %v; outcome=%+v", ok, test.wantOK, outcome)
			}
			if ok && (outcome.txid != target || outcome.status != test.want) {
				t.Fatalf("outcome=%+v, want txid=%s status=%q", outcome, target, test.want)
			}
		})
	}
}
