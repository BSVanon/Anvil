package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// returnSig is the payer's ALL|FORKID signature over the zero-amount split
// (one output, the payer's V − F) on the paid fixture.
func (f *channelPaidFixture) returnSig() string {
	f.t.Helper()
	record, _ := f.store.Get(f.channelID)
	split, err := channels.BuildReturn(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, f.scripts[0], f.scripts[1])
	if err != nil {
		f.t.Fatal(err)
	}
	digest, err := channels.SignatureHashFor(split)
	if err != nil {
		f.t.Fatal(err)
	}
	result, err := f.payerWallet.CreateSignature(context.Background(), sdkwallet.CreateSignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID:   sdkwallet.Protocol{SecurityLevel: 2, Protocol: channels.ProtocolName},
			KeyID:        f.channelID,
			Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeOther, Counterparty: f.nodeID},
		},
		HashToDirectlySign: digest,
	}, channels.Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(append(der, byte(channels.SignatureHash)))
}

// CH2-E on the wire: a close with returnSig before any update returns the
// whole deposit (V − F to the payer, no node output) and is broadcast before
// the 200; a returnSig over a paid split is bad-signature.
func TestChannelCloseRouteReturnsTheDepositBeforeAnyUpdate(t *testing.T) {
	f := newChannelPaidFixture(t)
	relay := &countingCloseRelay{}
	channels.NewScheduler(f.service, relay, channels.SchedulerOptions{Logger: slog.New(slog.NewTextHandler(discardWriter{}, nil))})
	transport := &channelWireCaptureTransport{handler: f.srv.Handler()}
	payer := authhttp.New(f.payerWallet, authhttp.WithHttpClientTransport(transport))
	path := "/.well-known/bsv-channel/v1/close"

	if err := sendChannelJSON(payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0), ReturnSig: f.signature(500)}); err == nil {
		t.Fatal("a returnSig over a paid split was accepted")
	}
	if status, body := transport.captured(); status != http.StatusPaymentRequired || body != "{\"error\":\"bad-signature\"}\n" {
		t.Fatalf("paid-split returnSig = %d %s", status, body)
	}
	status, body := fetchChannelJSON(t, payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0), ReturnSig: f.returnSig()})
	var answer channelCloseResponse
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK {
		t.Fatalf("return = %d %s (%v)", status, body, err)
	}
	record, _ := f.store.Get(f.channelID)
	if answer.ChannelID != f.channelID || answer.TxID != record.CloseTxID || answer.State != channels.StateClosing || relay.sent.Load() != 1 {
		t.Fatalf("return answer = %+v, record %s %s, %d broadcasts", answer, record.State, record.CloseTxID, relay.sent.Load())
	}
	closeTx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		t.Fatal(err)
	}
	if len(closeTx.Outputs) != 1 || closeTx.Outputs[0].Satoshis != 10_000-100 || !closeTx.Outputs[0].LockingScript.Equals(f.scripts[1]) {
		t.Fatalf("the return is not one payer output of V − F: %+v", closeTx.Outputs)
	}
	if f.update(1, 1_000, nil).Code != http.StatusPaymentRequired {
		t.Fatal("an update after the return was paid")
	}
	t.Logf("close body with returnSig: %s", body)
}
