package api

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// step2Refusals are the step-2 corpus quotes the node refuses before any
// offer: the relay validates its whole request first, the queue its message.
var step2Refusals = map[string]struct {
	status int
	code   string
}{
	"relay-default-body":      {http.StatusBadRequest, "ERR_RELAY_DESTINATION"},
	"relay-zero-byte-untyped": {http.StatusBadRequest, "ERR_INVALID_RELAY_BODY"},
	"queue-zero-byte-untyped": {http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY"},
}

// step2HeaderOnly are the quotes the node answers with a header-only offer:
// SDK 4.1.1's multipart retry of these calls would not be the quoted request
// (sdkFormKeepsShape), so the SDK is never invited to send one.
var step2HeaderOnly = map[string]bool{
	"queue-default-body": true, "queue-braces": true,
	"sidecar-fixed-default-body": true, "sidecar-fixed-typed-no-body": true, "sidecar-fixed-text-empty": true,
	"sidecar-dynamic-default-body": true, "sidecar-dynamic-delete-default-body": true,
}

// Rule 1 and rule 3 at the offer: every step-2 corpus quote is refused before
// any offer, offered on the header transport only, or offered on both; a
// quote is offered multipart exactly when its recorded multipart retry binds
// as the quote does, so no SDK 4.1.1 call can pay in a form that differs.
func TestSDK411Step2OffersAdvertiseOnlyShapesThatSurvive(t *testing.T) {
	corpus := readSDK411Corpus(t)
	nodes := newStep2Nodes(t)
	counts := map[string]int{}
	for _, v := range step2Vectors(t, "header") {
		if len(v.Steps) != 2 {
			continue // refused by BRC-31 authentication on both transports, as on base
		}
		n := nodes[v.Row]
		client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
		offer := client.send(n.prepare(v.Steps[0], n.quote()))
		if refusal, refused := step2Refusals[v.ID]; refused {
			require.Equal(t, refusal.status, offer.status, "%s %s", v.ID, offer.body)
			require.Contains(t, offer.body, refusal.code, v.ID)
			require.Empty(t, offer.header.Get(headerBRC105Prefix), v.ID)
			require.Empty(t, offer.header.Get(headerBRC105Transports), v.ID)
			counts["refused"]++
			continue
		}
		require.Equal(t, http.StatusPaymentRequired, offer.status, "%s %s", v.ID, offer.body)
		require.NotEmpty(t, offer.header.Get(headerBRC105Prefix), v.ID)
		multipart := sdk411Counterpart(corpus, v)
		if step2HeaderOnly[v.ID] {
			require.Empty(t, offer.header.Get(headerBRC105Transports), v.ID)
			require.True(t, sdk411QuoteMismatches[v.ID] || v.ID == "queue-braces" || v.ID == "sidecar-fixed-text-empty", v.ID)
			counts["header-only"]++
			continue
		}
		require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports), v.ID)
		require.True(t, httpHeaderListContains(offer.header.Get("Access-Control-Expose-Headers"), headerBRC105Transports), v.ID)
		require.False(t, sdk411QuoteMismatches[v.ID], v.ID)
		require.Equal(t, sdk411Binding(t, v.Steps[0]), sdk411Binding(t, multipart.Steps[1]), v.ID)
		counts["both"]++
	}
	require.Equal(t, map[string]int{"refused": 3, "header-only": 7, "both": 22}, counts)
}

// Every step-2 corpus vector the node offers on both transports, through the
// real handler chain, starting from each transport: the first paid attempt is
// left uncertain and its record names the quoted request, the other
// transport's form of the same SDK call recovers it and is served once (one
// relay sent, one message stored, one side-car forward), and the payment
// then buys nothing more.
func TestSDK411Step2CorpusReplaysThroughPaidRoutes(t *testing.T) {
	corpus := readSDK411Corpus(t)
	nodes := newStep2Nodes(t)
	// One payer and session per row (one handshake each), built on this
	// test; each subtest points the client at its own test, whose context
	// its requests carry and which ends with that subtest.
	payers := map[string]*brc105BuildingWallet{}
	clients := map[string]*sdk411Client{}
	for row, n := range nodes {
		payers[row] = payingClient(t, brc105BuiltValid)
		clients[row] = n.sdkClient(t, payers[row])
	}
	// queue-toll replays on a queue with a 25-satoshi owner toll, which the
	// payer's wallet pays in the same transaction as the node fee.
	tolled, tollScript := newStep2TolledQueueNode(t, 25)
	payers["toll"] = payingClient(t, brc105BuiltValid)
	clients["toll"] = tolled.sdkClient(t, payers["toll"])
	served := map[string]sdk411Reply{}
	replayed := 0
	for _, v := range corpus.Vectors {
		n, step2Row := nodes[v.Row]
		if !step2Row || len(v.Steps) != 2 || step2HeaderOnly[v.ID] || step2Refusals[v.ID].status != 0 {
			continue
		}
		payer := v.Row
		if v.ID == "queue-toll" {
			n, payer = tolled, "toll"
		}
		t.Run(v.ID+"/"+v.Transport, func(t *testing.T) {
			customer, client := payers[payer], clients[payer]
			client.t = t
			quoteID := n.quote()
			if payer == "toll" {
				customer.extra = []paidOut{{script: tollScript(), sats: 25}}
			}
			offer := client.send(n.prepare(v.Steps[0], quoteID))
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports))
			payment, txid := sdk411Payment(t, customer, offer.header, n.nodeHex)
			first := n.prepare(v.Steps[1].withPayment(t, *v.Payment, payment), quoteID)
			var second sdk411Step
			if other, ok := sdk411CounterpartOf(corpus, v); ok {
				second = n.prepare(other.Steps[1].withPayment(t, *other.Payment, payment), quoteID)
			} else {
				// SDK 4.1.1 pays a form body only with a nested form; the
				// header transport of the same call (another client's) is
				// the quoted request with the payment header.
				second = n.prepare(v.Steps[0], quoteID)
				headers := map[string]string{"x-bsv-payment": payment}
				for name, value := range second.Headers {
					headers[name] = value
				}
				second.Headers = headers
			}
			effects, inserted := n.effects(), n.node.inserted.Load()

			n.node.failNext.Store(true)
			pending := client.send(first)
			require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
			require.Contains(t, pending.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
			_, record, ok := n.srv.paymentGate.brc105.recovery.lookup(txid)
			require.True(t, ok)
			require.Equal(t, step2RecordBinding(t, n, v.Steps[0], first.multipart(), customer), record.Request,
				"the recovery record names the quoted request")
			require.Equal(t, effects, n.effects(), "nothing is served before the insertion is certain")

			recovered := client.send(second)
			require.Equal(t, http.StatusOK, recovered.status, recovered.body)
			require.Equal(t, offer.header.Get(headerBRC105Sats), recovered.header.Get(headerBRC105Paid))
			require.Equal(t, effects+1, n.effects(), "served once")
			require.Equal(t, inserted+1, n.node.inserted.Load(), "one insertion per payment")
			again := client.send(first)
			require.Equal(t, http.StatusBadRequest, again.status, again.body)
			require.Contains(t, again.body, "ERR_INVALID_DERIVATION_PREFIX")
			require.Equal(t, effects+1, n.effects(), "the payment buys nothing more")
			if v.Row != "POST /q/{id}" { // a stored message's ID is fresh
				if earlier, seen := served[v.ID]; seen {
					require.Equal(t, earlier.body, recovered.body, "both transports serve one request")
				}
				served[v.ID] = recovered
			}
			replayed++
		})
	}
	require.Equal(t, 49, replayed) // 22 offered on both, from each transport, 4 default-limits runs and the form-only call
}

// step2RecordBinding is what the recovery record of a paid attempt on quote
// names: a multipart attempt the versioned neutral binding (for a side-car,
// its request scope under the version tag), a header attempt base's form.
func step2RecordBinding(t *testing.T, n *step2Node, quote sdk411Step, multipart bool, payer wallet.Interface) string {
	t.Helper()
	quoted, _ := sdk411HandlerRequest(t, n.prepare(quote, ""))
	binding := brc105RecoveryBindingForType(quoted, quoted.Header.Get("Content-Type"))
	if multipart {
		binding = brc105RecoveryBindingForType(quoted, brc105NeutralContentType(quoted.Header.Get("Content-Type")))
	}
	if strings.HasPrefix(n.row, "*") {
		entry, ok := n.srv.sidecars.Get("x")
		require.True(t, ok)
		identity, err := payer.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		require.NoError(t, err)
		binding = bindSidecarRequest(quoted, entry, hex.EncodeToString(identity.PublicKey.Compressed()),
			sha256.Sum256(readAllBody(t, quoted))).binding
	}
	if multipart {
		return brc105MultipartRecoveryVersion + binding
	}
	return binding
}
