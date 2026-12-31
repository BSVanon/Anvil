package api

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"math/big"
	"net/http"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/counters"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/stretchr/testify/require"
)

func logLeakChannel(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(operation == "open", func(c *logLeakBoxCall, success bool) int {
		t := c.t
		_, nodeID, node := newKeyWallet(t)
		states := map[string]string{"fund": channels.StateOpened, "reissue": channels.StateAwaitingConfirmation, "close": channels.StateActive}
		f := newChannelLifecycleFixture(t, node, nodeID, c.s.TxID, 67, states[operation])
		trackLogLeakChannel(c, f)
		f.srv.publicURL = "https://node.invalid"
		path := "/.well-known/bsv-channel/v1/" + operation
		var request any
		var twin *transaction.Transaction
		var relay *countingCloseRelay
		switch operation {
		case "open":
			request = f.opening
		case "fund":
			beef := base64.StdEncoding.EncodeToString(f.fundBEEF)
			c.s.RegisterExact("deposit BEEF", beef)
			request = channelFundRequest{ChannelID: f.channelID, DepositBEEF: beef}
		case "reissue":
			var beef string
			twin, beef = logLeakChannelTwin(t, f)
			c.s.RegisterExact("replacement BEEF", beef)
			c.s.RegisterExact("replacement txid", twin.TxID().String())
			request = channelReissueRequest{ChannelID: f.channelID, DepositBEEF: beef, DepositVout: f.opening.DepositVout}
		case "close":
			relay = prepareLogLeakChannelClose(c, f)
			signature := f.closeSig(logLeakChannelSeq)
			c.s.RegisterExact("close signature", signature)
			request = channelCloseRequest{ChannelID: f.channelID, Seq: logLeakChannelSeq, CloseSig: signature}
		}
		before, existed := f.store.Get(f.channelID)
		payer := f.payerWallet
		refusal := logLeakPublicError(400, channels.CodeMalformed)
		if !success {
			switch operation {
			case "open":
				_, stranger, wallet := newKeyWallet(t)
				c.s.RegisterExact("different authenticated identity", stranger)
				payer = wallet
				refusal = logLeakPublicError(404, channels.CodeUnknownChannel)
			case "close":
				request = logLeakBoxJSON{"channelId": f.channelID, "seq": c.s.Body, "closeSig": request.(channelCloseRequest).CloseSig}
			default:
				request = logLeakBoxJSON{"channelId": f.channelID, "depositBeef": c.s.Body}
			}
		}
		answer := c.request(f.srv, payer, http.MethodPost, path, logLeakBoxMarshal(t, request), nil)
		after, exists := f.store.Get(f.channelID)
		if !success {
			c.refuse(answer, refusal, nil)
			require.Equal(t, existed, exists)
			require.Equal(t, before, after)
			if relay != nil {
				require.Zero(t, relay.sent.Load())
			}
			return 0
		}
		require.True(t, exists)
		want := logLeakBoxJSON{"channelId": f.channelID}
		switch operation {
		case "open":
			require.False(t, existed)
			require.Equal(t, channels.StateOpened, after.State)
			require.Equal(t, f.opening.DepositTxID, after.DepositTxID)
			require.Equal(t, f.opening.PayerIdentityKey, after.PayerIdentityKey)
			logLeakRefundField(c, want, after.RefundSignature)
		case "fund":
			require.Equal(t, channels.StateOpened, before.State)
			require.Equal(t, channels.StateAwaitingConfirmation, after.State)
			require.Equal(t, f.fundBEEF, after.DepositBEEF)
			want["state"] = channels.StateAwaitingConfirmation
		case "reissue":
			require.Equal(t, channels.StateAwaitingConfirmation, before.State)
			require.Equal(t, channels.StateActive, after.State)
			require.Equal(t, twin.TxID().String(), after.DepositTxID)
			require.NotEqual(t, before.RefundSignature, after.RefundSignature)
			logLeakRefundField(c, want, after.RefundSignature)
		case "close":
			logLeakChannelCloseFields(c, want, relay, after)
		}
		c.accept(answer, want)
		return 1
	})
}

func logLeakRefundField(c *logLeakBoxCall, want logLeakBoxJSON, signature string) {
	c.t.Helper()
	require.NotEmpty(c.t, signature)
	c.s.RegisterExact("refund signature", signature)
	want["refundSig"] = signature
}

func trackLogLeakChannel(c *logLeakBoxCall, f *channelPaidFixture) {
	if seeded, ok := f.store.Get(f.channelID); ok {
		require.NotEmpty(c.t, seeded.RefundSignature)
		c.s.RegisterExact("seeded refund signature", seeded.RefundSignature)
	}
	c.s.RegisterExact("payer identity", f.opening.PayerIdentityKey)
	c.s.RegisterExact("deposit txid", f.opening.DepositTxID)
	for field, value := range map[string]uint64{
		"deposit output": uint64(f.opening.DepositVout), "deposit value": f.opening.DepositValue,
		"refund locktime": uint64(f.opening.RefundLockTime), "channel fee": f.opening.Fee,
	} {
		c.s.RegisterExact(field, strconv.FormatUint(value, 10))
	}
}

// Sign the same deposit template a second time with the fixture's funding key.
func logLeakChannelTwin(t *testing.T, f *channelPaidFixture) (*transaction.Transaction, string) {
	t.Helper()
	twin := f.deposit.Clone()
	digest, err := twin.CalcInputSignatureHash(0, sighash.AllForkID)
	require.NoError(t, err)
	r, s, err := ecdsa.Sign(rand.Reader, (*ecdsa.PrivateKey)(f.funder), digest)
	require.NoError(t, err)
	order := f.funder.Curve.Params().N
	if s.Cmp(new(big.Int).Rsh(new(big.Int).Set(order), 1)) > 0 {
		s.Sub(order, s)
	}
	der, err := (&ec.Signature{R: r, S: s}).ToDER()
	require.NoError(t, err)
	unlock := &script.Script{}
	require.NoError(t, unlock.AppendPushData(append(der, byte(sighash.AllForkID))))
	require.NoError(t, unlock.AppendPushData(f.funder.PubKey().Compressed()))
	twin.Inputs[0].UnlockingScript = unlock
	const height = 91
	channelPaidProof(twin, height)
	f.chain.roots[height] = *twin.TxID()
	beef, err := twin.AtomicBEEF(false)
	require.NoError(t, err)
	return twin, base64.StdEncoding.EncodeToString(beef)
}

const logLeakChannelSeq, logLeakChannelAmount = 73, 1739

func prepareLogLeakChannelClose(c *logLeakBoxCall, f *channelPaidFixture) *countingCloseRelay {
	t := c.t
	t.Helper()
	c.s.RegisterExact("update sequence", channelNo(logLeakChannelSeq))
	c.s.RegisterExact("update amount", channelNo(logLeakChannelAmount))
	signature := f.signature(logLeakChannelAmount)
	c.s.RegisterExact("update signature", signature)
	headers := make(http.Header)
	headers.Set(headerChannelID, f.channelID)
	headers.Set(headerChannelSeq, channelNo(logLeakChannelSeq))
	headers.Set(headerChannelAmount, channelNo(logLeakChannelAmount))
	headers.Set(headerChannelSig, signature)
	before := f.served.Load()
	paid := logLeakBoxCounter(counters.Paid.Name())
	answer := c.request(f.srv, nil, http.MethodGet, channelPaidPath, "", headers)
	require.Equal(t, http.StatusOK, answer.code)
	require.Empty(t, answer.body)
	require.Equal(t, before+1, f.served.Load())
	require.Equal(t, paid+1, logLeakBoxCounter(counters.Paid.Name()), "accepted channel payment")
	require.Equal(t, channelNo(logLeakChannelSeq), answer.header.Get(headerChannelSeq))
	answer.header.Del(headerChannelSeq)
	checkLogLeak(t, c.id+"/payment setup headers", c.s.InHeaders(answer.header))
	rec, ok := f.store.Get(f.channelID)
	require.True(t, ok)
	require.EqualValues(t, logLeakChannelSeq, rec.LastSequence)
	require.EqualValues(t, logLeakChannelAmount, rec.LastAmount)
	relay := &countingCloseRelay{}
	channels.NewScheduler(f.service, relay, channels.SchedulerOptions{})
	return relay
}

func logLeakChannelCloseFields(c *logLeakBoxCall, want logLeakBoxJSON, relay *countingCloseRelay, after *channels.Record) {
	c.t.Helper()
	require.EqualValues(c.t, 1, relay.sent.Load())
	require.Equal(c.t, channels.StateClosing, after.State)
	tx, err := transaction.NewTransactionFromBytes(relay.first(c.t))
	require.NoError(c.t, err)
	require.Equal(c.t, tx.TxID().String(), after.CloseTxID)
	assertBroadcastSplit(c.t, relay.first(c.t), after, logLeakChannelAmount)
	c.s.RegisterExact("broadcast close txid", after.CloseTxID)
	want["txid"], want["state"] = after.CloseTxID, channels.StateClosing
}

func logLeakAdminChannel(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		_, nodeID, node := newKeyWallet(t)
		f := newChannelLifecycleFixture(t, node, nodeID, c.s.TxID, 67, channels.StateActive)
		trackLogLeakChannel(c, f)
		relay := prepareLogLeakChannelClose(c, f)
		f.srv.authToken = c.s.Form
		token := c.s.Form
		if !success {
			token = c.s.Body
		}
		answer := c.request(f.srv, nil, http.MethodPost, "/admin/channels/"+f.channelID+"/"+operation,
			"", http.Header{"Authorization": {"Bearer " + token}})
		after, ok := f.store.Get(f.channelID)
		require.True(t, ok)
		if !success {
			contract := admitAuthRequired.withHeaders(brc31Headers.header(false))
			c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
			contract.check(t, answer.code, answer.header, string(answer.body), c.s)
			require.Equal(t, channels.StateActive, after.State)
			require.False(t, after.ReturnMarked)
			require.Zero(t, relay.sent.Load())
			return 0
		}
		want := logLeakBoxJSON{"channelId": f.channelID}
		if operation == "close" {
			logLeakChannelCloseFields(c, want, relay, after)
		} else {
			require.True(t, after.ReturnMarked)
			require.Zero(t, relay.sent.Load())
			want = logLeakBoxJSON{
				"channelId": f.channelID, "payerIdentityKey": f.opening.PayerIdentityKey,
				"state": channels.StateActive, "openedAt": after.OpenedAt, "depositTxid": f.opening.DepositTxID,
				"depositVout": f.opening.DepositVout, "depositValue": f.opening.DepositValue, "fee": f.opening.Fee,
				"refundLockTime": f.opening.RefundLockTime, "confirmed": true, "lastSeq": logLeakChannelSeq,
				"lastAmount": logLeakChannelAmount, "closeDueHeight": f.opening.RefundLockTime - 10, "returnMarked": true,
				"earningsInserted": false, "earningsRefused": false, "writeUncertain": false,
			}
		}
		c.accept(answer, want)
		return 1
	})
}
