package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// sdk411RoutePrice is the node price of /broadcast and POST /data in the
// replay fixture.
const sdk411RoutePrice = 10

// sdk411InsertWallet makes the next insertion uncertain on request, so a
// recovery record stays for the retry to find.
type sdk411InsertWallet struct {
	wallet.Interface
	failNext atomic.Bool
	inserted atomic.Int32
}

func (w *sdk411InsertWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, originator string) (*wallet.InternalizeActionResult, error) {
	if w.failNext.Swap(false) {
		return nil, errors.New("insertion interrupted")
	}
	result, err := w.Interface.InternalizeAction(ctx, args, originator)
	if err == nil {
		w.inserted.Add(1)
	}
	return result, err
}

// newSDK411Fixture is the paid storage node with /broadcast and POST /data
// priced too, a validator and an envelope store.
func newSDK411Fixture(t *testing.T) (*storageUploadFixture, *sdk411InsertWallet) {
	t.Helper()
	return newSDK411FixtureWith(t, nil)
}

func newSDK411FixtureWith(t *testing.T, configure func(*ServerConfig)) (*storageUploadFixture, *sdk411InsertWallet) {
	t.Helper()
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })
	proofs, err := spv.NewProofStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = proofs.Close() })
	envelopes, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = envelopes.Close() })
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.HeaderStore, c.ProofStore, c.EnvelopeStore, c.Validator = hs, proofs, envelopes, spv.NewValidator(hs)
		c.EndpointPrices["/broadcast"] = sdk411RoutePrice
		c.EndpointPrices["/data"] = sdk411RoutePrice
		if configure != nil {
			configure(c)
		}
	})
	node := &sdk411InsertWallet{Interface: f.srv.paymentGate.brc105.wallet}
	f.srv.paymentGate.brc105.wallet = node
	return f, node
}

func sdk411Counterpart(corpus sdk411Corpus, v sdk411Vector) sdk411Vector {
	other, ok := sdk411CounterpartOf(corpus, v)
	if !ok {
		panic("no counterpart for " + v.ID)
	}
	return other
}

// sdk411CounterpartOf is the same SDK call recorded on the other transport.
// A call SDK 4.1.1 always pays with a form (a body that is itself a form)
// has none.
func sdk411CounterpartOf(corpus sdk411Corpus, v sdk411Vector) (sdk411Vector, bool) {
	want := "multipart"
	if strings.HasPrefix(v.Transport, "multipart") {
		want = "header"
	}
	for _, other := range corpus.Vectors {
		if other.ID == v.ID && other.Transport == want {
			return other, true
		}
	}
	return sdk411Vector{}, false
}

func sdk411Replayable(v sdk411Vector) bool {
	switch v.Row {
	case "POST /upload", "POST /renew", "POST /broadcast", "POST /data":
		return len(v.Steps) == 2 && !sdk411QuoteMismatches[v.ID] && !strings.HasSuffix(v.ID, "-no-body") &&
			!strings.HasSuffix(v.ID, "-zero-byte-untyped") // refused before any offer
	}
	return false
}

// Every replayable corpus vector on the opted-in routes, through the real
// handler chain, starting from each transport: the offer advertises both, the
// first paid attempt is left uncertain and its recovery record names the
// quoted request, the other transport's form of the same SDK call recovers it,
// and the payment then buys nothing more (storage replays its saved result).
func TestSDK411CorpusReplaysThroughPaidRoutes(t *testing.T) {
	corpus := readSDK411Corpus(t)
	f, node := newSDK411Fixture(t)
	renewOwner := payingClient(t, brc105BuiltValid)
	reserved, err := fetchStorageResult(t, authhttp.New(renewOwner, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging()),
		"/upload", fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60}`, len(sdk411RenewData)), "")
	require.NoError(t, err)
	link, _ := resultUploadLink(t, reserved)
	require.Equal(t, http.StatusOK, storageDirectPut(t, f, link, sdk411RenewData).Code)
	base := node.inserted.Load()

	// One SDK caller per identity, as a wallet keeps one session per server.
	payer := payingClient(t, brc105BuiltValid)
	payerClient := newSDK411Client(t, payer, f.client, "https://storage.invalid", f.nodeHex)
	renewClient := newSDK411Client(t, renewOwner, f.client, "https://storage.invalid", f.nodeHex)
	served := map[string]sdk411Reply{}
	replayed := 0
	for _, v := range corpus.Vectors {
		if !sdk411Replayable(v) {
			continue
		}
		t.Run(v.ID+"/"+v.Transport, func(t *testing.T) {
			customer, client := payer, payerClient
			if v.Row == "POST /renew" {
				customer, client = renewOwner, renewClient // a renewal names the uploader's own file
			}
			quote, first := v.Steps[0], v.Steps[1]
			offer := client.send(quote)
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports))
			require.True(t, httpHeaderListContains(offer.header.Get("Access-Control-Expose-Headers"), headerBRC105Transports))
			payment, txid := sdk411Payment(t, customer, offer.header, f.nodeHex)
			first = first.withPayment(t, *v.Payment, payment)
			other := sdk411Counterpart(corpus, v)
			second := other.Steps[1].withPayment(t, *other.Payment, payment)

			node.failNext.Store(true)
			pending := client.send(first)
			require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
			require.Contains(t, pending.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
			_, record, ok := f.srv.paymentGate.brc105.recovery.lookup(txid)
			require.True(t, ok)
			want := sdk411Binding(t, quote)
			switch {
			case v.Row == "POST /upload" || v.Row == "POST /renew":
				want = brc105StorageRecoveryVersion + want
			case first.multipart():
				want = brc105MultipartRecoveryVersion + want
			default:
				// A header record keeps base's form: the type as sent.
				quoted, _ := sdk411HandlerRequest(t, quote)
				want = brc105RecoveryBindingForType(quoted, quoted.Header.Get("Content-Type"))
			}
			require.Equal(t, want, record.Request, "the recovery record names the quoted request")

			recovered := client.send(second)
			require.Equal(t, http.StatusOK, recovered.status, recovered.body)
			require.Equal(t, fmt.Sprint(offer.header.Get(headerBRC105Sats)), recovered.header.Get(headerBRC105Paid))
			again := client.send(first)
			if strings.HasPrefix(v.Row, "POST /upload") || v.Row == "POST /renew" {
				require.Equal(t, recovered.status, again.status)
				require.Equal(t, recovered.body, again.body, "storage replays its saved result")
			} else {
				require.Equal(t, http.StatusBadRequest, again.status, again.body)
				require.Contains(t, again.body, "ERR_INVALID_DERIVATION_PREFIX")
				if earlier, seen := served[v.ID]; seen {
					require.Equal(t, earlier.body, recovered.body, "both transports serve one request")
				}
				served[v.ID] = recovered
			}
			replayed++
		})
	}
	require.Equal(t, 23, replayed)
	require.EqualValues(t, 23, node.inserted.Load()-base, "one insertion per payment")
}

// The corpus shapes the opted-in routes can never serve are refused before
// any offer, so an SDK caller never pays for them (rule 1), and the
// typed-empty JSON body is refused by BRC-31 authentication as on main.
func TestSDK411UnservableShapesNeverGetAnOffer(t *testing.T) {
	corpus := readSDK411Corpus(t)
	f, node := newSDK411Fixture(t)
	want := map[string]struct {
		status int
		body   string
	}{
		"broadcast-default-body": {400, "invalid BEEF request"}, "broadcast-zero-byte-untyped": {400, "invalid BEEF request"},
		"broadcast-no-body": {400, "invalid BEEF request"}, "data-default-body": {422, "envelope rejected"},
		"data-zero-byte-untyped": {400, "invalid envelope JSON"},
		"broadcast-typed-empty":  {401, ""}, "data-typed-empty": {401, ""},
	}
	checked := 0
	for _, v := range corpus.Vectors {
		expect, listed := want[v.ID]
		if !listed {
			continue
		}
		client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
		reply := client.send(v.Steps[0])
		require.Equal(t, expect.status, reply.status, "%s %s", v.ID, reply.body)
		require.Contains(t, reply.body, expect.body)
		require.Empty(t, reply.header.Get(headerBRC105Prefix), v.ID)
		require.Empty(t, reply.header.Get(headerBRC105Transports), v.ID)
		checked++
	}
	require.Equal(t, 14, checked)
	require.Zero(t, node.inserted.Load())
}

// Every paid row with a body now accepts multipart: each corpus form is
// recognized by its row alone (a side-car's by the matched entry).
func TestSDK411EveryCorpusRowIsRecognized(t *testing.T) {
	for _, v := range readSDK411Corpus(t).Vectors {
		if len(v.Steps) != 2 || !v.Steps[1].multipart() {
			continue
		}
		r, _ := sdk411HandlerRequest(t, v.Steps[0])
		r.Header.Set("Content-Type", v.Steps[1].Headers["content-type"])
		_, opted := brc105MultipartRow(r)
		require.True(t, opted, v.ID)
		require.NotEmpty(t, brc105WireBoundary(r), v.ID)
	}
}
