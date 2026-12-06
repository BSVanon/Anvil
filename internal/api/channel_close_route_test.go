package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// closeSig is the payer's §7.2 detached signature for seq on the paid fixture.
func (f *channelPaidFixture) closeSig(seq uint64) string {
	f.t.Helper()
	digest := sha256.Sum256(channels.CloseSigningBytes(f.channelID, seq))
	result, err := f.payerWallet.CreateSignature(context.Background(), sdkwallet.CreateSignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID:   sdkwallet.Protocol{SecurityLevel: 2, Protocol: channels.ProtocolName},
			KeyID:        f.channelID,
			Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeOther, Counterparty: f.nodeID},
		},
		HashToDirectlySign: digest[:],
	}, channels.Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(der)
}

// countingCloseRelay counts the close broadcasts and keeps their bytes.
type countingCloseRelay struct {
	sent atomic.Int32
	mu   sync.Mutex
	raws [][]byte
}

func (r *countingCloseRelay) BroadcastClose(raw []byte) error {
	r.mu.Lock()
	r.raws = append(r.raws, append([]byte(nil), raw...))
	r.mu.Unlock()
	r.sent.Add(1)
	return nil
}

// first returns the bytes of the first broadcast.
func (r *countingCloseRelay) first(t *testing.T) []byte {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.raws) == 0 {
		t.Fatal("no close was broadcast")
	}
	return r.raws[0]
}

// assertBroadcastSplit decodes a broadcast close and checks that it is the
// §4.4 split for amount: the node amount to N's P2PKH script, the payer's
// change (V − F − amount) to P's, one input spending the deposit, and the txid
// the record stores (CH2-C4).
func assertBroadcastSplit(t *testing.T, raw []byte, record *channels.Record, amount uint64) {
	t.Helper()
	closeTx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatalf("decode broadcast close: %v", err)
	}
	payerKey, _ := hex.DecodeString(record.PayerKey)
	nodeKey, _ := hex.DecodeString(record.NodeKey)
	payerScript, _ := channels.P2PKHScript(payerKey)
	nodeScript, _ := channels.P2PKHScript(nodeKey)
	if len(closeTx.Outputs) != 2 || closeTx.Outputs[0].Satoshis != amount || !bytes.Equal(*closeTx.Outputs[0].LockingScript, *nodeScript) ||
		closeTx.Outputs[1].Satoshis != record.DepositValue-record.Fee-amount || !bytes.Equal(*closeTx.Outputs[1].LockingScript, *payerScript) {
		t.Fatalf("broadcast close is not the split for %d (node %d to N, change to P): %+v", amount, amount, closeTx.Outputs)
	}
	if len(closeTx.Inputs) != 1 || closeTx.Inputs[0].SourceTXID.String() != record.DepositTxID || closeTx.TxID().String() != record.CloseTxID {
		t.Fatalf("broadcast close does not spend the deposit as the stored close %s: %+v", record.CloseTxID, closeTx)
	}
}

// C11 on the wire: the payer's close is broadcast before the 200, carries the
// stored txid, and a replay answers the same body; stale names lastSeq.
func TestChannelCloseRouteBroadcastsBeforeAnsweringAndReplays(t *testing.T) {
	f := newChannelPaidFixture(t)
	relay := &countingCloseRelay{}
	channels.NewScheduler(f.service, relay, channels.SchedulerOptions{Logger: slog.New(slog.NewTextHandler(discardWriter{}, nil))})
	transport := &channelWireCaptureTransport{handler: f.srv.Handler()}
	payer := authhttp.New(f.payerWallet, authhttp.WithHttpClientTransport(transport))
	path := "/.well-known/bsv-channel/v1/close"

	status, body := fetchChannelJSON(t, payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 0, CloseSig: f.closeSig(0)})
	if status != http.StatusConflict || body != "{\"error\":\"nothing-to-close\"}\n" {
		t.Fatalf("close before any update = %d %s", status, body)
	}
	if f.update(1, 1_000, nil).Code != http.StatusOK || f.update(2, 1_500, nil).Code != http.StatusOK {
		t.Fatal("updates were not accepted")
	}
	status, body = fetchChannelJSON(t, payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 1, CloseSig: f.closeSig(1)})
	if status != http.StatusConflict || body != "{\"error\":\"stale\",\"seq\":2}\n" {
		t.Fatalf("stale close = %d %s", status, body)
	}
	if err := sendChannelJSON(payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(1)}); err == nil {
		t.Fatal("bad closeSig was not refused")
	}
	if badStatus, badBody := transport.captured(); badStatus != http.StatusPaymentRequired || badBody != "{\"error\":\"bad-signature\"}\n" {
		t.Fatalf("bad closeSig = %d %s", badStatus, badBody)
	}
	for _, malformed := range []any{
		map[string]any{"channelId": f.channelID, "seq": "2", "closeSig": f.closeSig(2)},
		map[string]any{"channelId": f.channelID, "seq": 2, "closeSig": f.closeSig(2), "extra": 1},
		map[string]any{"channelId": f.channelID, "seq": 2},
	} {
		if status, body := fetchChannelJSON(t, payer, path, malformed); status != http.StatusBadRequest || body != "{\"error\":\"malformed\"}\n" {
			t.Fatalf("malformed %v = %d %s", malformed, status, body)
		}
	}
	if record, _ := f.store.Get(f.channelID); record.State != channels.StateActive || relay.sent.Load() != 0 {
		t.Fatalf("refusals touched the channel: %s, %d broadcasts", record.State, relay.sent.Load())
	}

	status, body = fetchChannelJSON(t, payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2)})
	record, _ := f.store.Get(f.channelID)
	var answer channelCloseResponse
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK {
		t.Fatalf("close = %d %s (%v)", status, body, err)
	}
	if answer.ChannelID != f.channelID || answer.TxID != record.CloseTxID || answer.State != channels.StateClosing || record.CloseTxID == "" {
		t.Fatalf("close answer = %+v, record %s %s", answer, record.State, record.CloseTxID)
	}
	if relay.sent.Load() != 1 || record.CloseBroadcastHeight != 100 || record.LastAmount != 1_500 {
		t.Fatalf("broadcast before the answer: %d sent, height %d, amount %d", relay.sent.Load(), record.CloseBroadcastHeight, record.LastAmount)
	}
	assertBroadcastSplit(t, relay.first(t), record, 1_500)
	for _, key := range []string{"payerIdentityKey", "payerKey", "nodeKey", "closeTx", "refundSig", "latestSig"} {
		if strings.Contains(body, key) {
			t.Fatalf("close answer leaks %s: %s", key, body)
		}
	}
	againStatus, again := fetchChannelJSON(t, payer, path, channelCloseRequest{ChannelID: f.channelID, Seq: 2, CloseSig: f.closeSig(2)})
	if againStatus != http.StatusOK || again != body || relay.sent.Load() != 1 {
		t.Fatalf("replayed close = %d %s (first %s), %d broadcasts", againStatus, again, body, relay.sent.Load())
	}
	if f.update(3, 2_000, nil).Code != http.StatusPaymentRequired {
		t.Fatal("an update after the close was paid")
	}
}

// Anyone but the payer, and an unknown channel, get fund's unknown-channel
// answer, byte for byte; an unauthenticated close is refused before the body.
func TestChannelCloseRouteHidesOwnerAndRequiresBRC31(t *testing.T) {
	srv, existingID, _, payer, other, capture := channelRouteServer(t)
	closePath, fundPath := "/.well-known/bsv-channel/v1/close", "/.well-known/bsv-channel/v1/fund"
	sig := strings.Repeat("30", 36)
	if err := sendChannelJSON(other, fundPath, channelFundRequest{ChannelID: existingID, DepositBEEF: "AA=="}); err == nil {
		t.Fatal("wrong-owner fund was not refused")
	}
	fundStatus, fundBody := capture.captured()
	if err := sendChannelJSON(other, closePath, channelCloseRequest{ChannelID: existingID, Seq: 1, CloseSig: sig}); err == nil {
		t.Fatal("wrong-owner close was not refused")
	}
	otherStatus, otherBody := capture.captured()
	if err := sendChannelJSON(payer, closePath, channelCloseRequest{ChannelID: strings.Repeat("ff", 32), Seq: 1, CloseSig: sig}); err == nil {
		t.Fatal("unknown-channel close was not refused")
	}
	unknownStatus, unknownBody := capture.captured()
	if fundStatus != http.StatusPaymentRequired || otherStatus != fundStatus || unknownStatus != fundStatus || otherBody != fundBody || unknownBody != fundBody {
		t.Fatalf("fund=(%d,%q) other=(%d,%q) unknown=(%d,%q)", fundStatus, fundBody, otherStatus, otherBody, unknownStatus, unknownBody)
	}
	// The payer of a channel with no update: the signature is checked first.
	if err := sendChannelJSON(payer, closePath, channelCloseRequest{ChannelID: existingID, Seq: 0, CloseSig: sig}); err == nil {
		t.Fatal("a non-DER closeSig was accepted")
	}
	if status, body := capture.captured(); status != http.StatusPaymentRequired || body != "{\"error\":\"bad-signature\"}\n" {
		t.Fatalf("payer close with a non-DER closeSig = %d %s", status, body)
	}
	raw, _ := json.Marshal(channelCloseRequest{ChannelID: existingID, Seq: 0, CloseSig: sig})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, closePath, strings.NewReader(string(raw)))
	request.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated close = %d %s", recorder.Code, recorder.Body.String())
	}
}
