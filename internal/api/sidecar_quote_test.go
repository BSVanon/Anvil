package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const sidecarSecret402 = "side-car-402-body"

func dynamicPricing(max int64) func(*sidecar.Entry) {
	return func(e *sidecar.Entry) { e.Pricing, e.MaxPriceSats = sidecar.PricingSidecar, max }
}

// quoting answers an unpaid forward 402 with the price headers values (none
// when empty) and a body the client must never see; a paid forward is served.
func quoting(values ...string) func(http.ResponseWriter, sidecarCall) {
	return func(w http.ResponseWriter, call sidecarCall) {
		if call.header.Get(sidecar.HeaderPaymentAccepted) == "true" {
			_, _ = io.WriteString(w, "served")
			return
		}
		for _, value := range values {
			w.Header().Add(sidecar.HeaderPrice, value)
		}
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, sidecarSecret402)
	}
}

// A side-car price in range becomes the node's standard 402 for that price,
// bound to the challenge's prefix in the durable prefix journal; the paid
// retry is forwarded once with that price, Accepted and the txid.
func TestSidecarDynamicPriceInRangeChallengesAndForwardsReceipt(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	client := payingClient(t, brc105BuiltValid)
	status, body, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "served", body)
	require.Equal(t, "50", capture.offer.Header.Get(headerBRC105Sats))
	prefix := capture.offer.Header.Get(headerBRC105Prefix)
	require.NotEmpty(t, prefix)
	require.NotContains(t, string(capture.offerBytes), sidecarSecret402)
	require.Contains(t, string(capture.offerBytes), `"code":"ERR_PAYMENT_REQUIRED"`)

	calls := f.stub.recorded()
	require.Len(t, calls, 2)
	id := identityHex(t, client)
	require.Equal(t, sidecar.Caller{IdentityKey: id}, verifiedCaller(t, f.secrets, calls[0]))
	paid := verifiedCaller(t, f.secrets, calls[1])
	require.Equal(t, sidecar.Caller{IdentityKey: id, SatoshisPaid: 50, Accepted: true, Txid: paymentTxid(t, capture.payment())}, paid)
	require.GreaterOrEqual(t, paid.SatoshisPaid, int64(50))
	require.Equal(t, []uint64{50}, f.wallet.internalized())

	journal, err := os.ReadFile(f.srv.paymentGate.brc105.prefixes.path)
	require.NoError(t, err)
	var bound brc105PrefixRecord
	for _, line := range strings.Split(strings.TrimSpace(string(journal)), "\n")[1:] {
		var rec brc105PrefixRecord
		require.NoError(t, decodeBRC105PrefixRecord(line, &rec))
		if rec.Op == "issue" && rec.Prefix == prefix {
			bound = rec
		}
	}
	require.EqualValues(t, 50, bound.Price, "the price is bound in the prefix's issue record")
	require.Len(t, bound.Scope, 64)
}

// Any other side-car 402 is a 502 and its body is never shown: a price over
// max_price_sats, 0, malformed or not canonical decimal, missing, or named
// twice. No challenge is issued and nothing is charged.
func TestSidecarDynamicInvalidQuotesAre502(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), nil)
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"over the maximum", []string{"101"}},
		{"zero", []string{"0"}},
		{"malformed", []string{"5x"}},
		{"signed", []string{"+5"}},
		{"leading zero", []string{"050"}},
		{"fraction", []string{"5.0"}},
		{"exponent", []string{"1e2"}},
		{"word", []string{"5 sats"}},
		{"missing", nil},
		{"twice", []string{"5", "5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.stub.setReply(quoting(tc.values...))
			before := len(f.stub.recorded())
			status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltValid), http.MethodGet, "/svc/x/a", nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadGateway, status)
			require.Contains(t, body, `"code":"ERR_SIDECAR_UNAVAILABLE"`)
			require.NotContains(t, body, sidecarSecret402)
			require.Nil(t, capture.offer)
			require.Empty(t, capture.payment())
			require.Len(t, f.stub.recorded(), before+1)
		})
	}
	require.Empty(t, f.wallet.internalized())
}

// The bound price holds when the side-car names another after the challenge:
// the paid retry is charged and forwarded at the bound price. A side-car that
// answers a paid forward 402 gets a 502, never a second challenge, and the
// payment bought that one attempt.
func TestSidecarDynamicBoundPriceCannotChange(t *testing.T) {
	var unpaid atomic.Int32
	f := newPaidSidecarFixture(t, dynamicPricing(100), func(w http.ResponseWriter, call sidecarCall) {
		if call.header.Get(sidecar.HeaderPaymentAccepted) == "true" {
			_, _ = io.WriteString(w, "served")
			return
		}
		price := "50"
		if unpaid.Add(1) > 1 {
			price = "80"
		}
		quoting(price)(w, call)
	})
	client := payingClient(t, brc105BuiltValid)
	status, _, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	// After its first quote the side-car names 80, but the paid retry is not
	// asked again: one quote, one paid forward at the bound 50.
	calls := f.stub.recorded()
	require.Len(t, calls, 2)
	require.EqualValues(t, 1, unpaid.Load())
	require.EqualValues(t, 50, verifiedCaller(t, f.secrets, calls[1]).SatoshisPaid)
	require.Equal(t, "50", capture.offer.Header.Get(headerBRC105Sats))
	require.Equal(t, []uint64{50}, f.wallet.internalized())

	f.stub.setReply(func(w http.ResponseWriter, call sidecarCall) { // asks again even when paid
		w.Header().Set(sidecar.HeaderPrice, "80")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, sidecarSecret402)
	})
	status, body, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadGateway, status)
	require.NotContains(t, body, sidecarSecret402)
	require.Equal(t, "80", capture.offer.Header.Get(headerBRC105Sats))
	require.Len(t, f.stub.recorded(), 4)
	require.Equal(t, []uint64{50, 80}, f.wallet.internalized())
}

// An underpaid retry is refused by the gate before any wallet action, and
// only the unpaid quote reached the side-car.
func TestSidecarDynamicUnderpaidRetryRefused(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltUnderpaid), http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, `"code":"ERR_PAYMENT_FAILED"`)
	require.Equal(t, "50", capture.offer.Header.Get(headerBRC105Sats))
	require.Len(t, f.stub.recorded(), 1)
	require.Empty(t, f.wallet.internalized())
}

// A payment that matches no bound challenge is not covered (402) and never
// reaches the gate: a prefix bound to another request, a bound price now over
// the entry's max_price_sats, or another payment method. Nothing is
// forwarded or consumed.
func TestSidecarDynamicUnboundPaymentIsNotCovered(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	client := payingClient(t, brc105BuiltValid)
	status, _, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	payment := capture.payment()
	notCovered := func(path string, headers map[string]string) {
		t.Helper()
		before := len(f.stub.recorded())
		// AuthFetch refuses a 402 that carries no BRC-105 challenge, as it
		// refuses storage's uncovered 402; the capture holds the answer.
		_, _, capture, err := f.fetch(t, client, http.MethodGet, path, headers, nil)
		require.Error(t, err, path)
		require.NotNil(t, capture.offer, path)
		require.Equal(t, http.StatusPaymentRequired, capture.offer.StatusCode, path)
		require.Contains(t, string(capture.offerBytes), `"code":"ERR_PAYMENT_REQUIRED"`, path)
		require.Empty(t, capture.offer.Header.Get(headerBRC105Prefix), path)
		require.Len(t, f.stub.recorded(), before, path)
		require.Equal(t, []uint64{50}, f.wallet.internalized(), path)
	}
	notCovered("/svc/x/b", map[string]string{HeaderBSVPayment: payment})
	notCovered("/svc/x/a?other=1", map[string]string{HeaderBSVPayment: payment})
	notCovered("/svc/x/a", map[string]string{HeaderBSVPayment: "00"})
	notCovered("/svc/x/a", map[string]string{headerBRC121Beef: "AAAA"})

	entry, ok := f.srv.sidecars.Get("x")
	require.True(t, ok)
	entry.MaxPriceSats = 10
	require.NoError(t, f.srv.sidecars.Set(entry))
	notCovered("/svc/x/a", map[string]string{HeaderBSVPayment: payment})
}

// The operator is never charged on a dynamic side-car: a quote to the
// operator is a 502, with no challenge; a side-car that serves the operator's
// identity is forwarded with 0 and false.
func TestSidecarDynamicOperatorNeverCharged(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	status, body, capture, err := f.fetch(t, f.operator, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadGateway, status)
	require.NotContains(t, body, sidecarSecret402)
	require.Nil(t, capture.offer)
	f.stub.setReply(func(w http.ResponseWriter, call sidecarCall) {
		if call.header.Get(sidecar.HeaderIdentityKey) == f.opHex {
			_, _ = io.WriteString(w, "operator")
			return
		}
		quoting("50")(w, call)
	})
	status, body, capture, err = f.fetch(t, f.operator, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "operator", body)
	require.Nil(t, capture.offer)
	calls := f.stub.recorded()
	require.Equal(t, sidecar.Caller{IdentityKey: f.opHex}, verifiedCaller(t, f.secrets, calls[len(calls)-1]))
	require.Empty(t, f.wallet.internalized())
}

// A side-car 402 on an uncharged forward becomes a coded 502, without an
// offer or any of the upstream response.
func TestSidecarPriceHeaderIgnoredWithoutSidecarPricing(t *testing.T) {
	for _, configure := range []func(*sidecar.Entry){nil, func(e *sidecar.Entry) { e.Auth = "none" }} {
		f := newPaidSidecarFixture(t, configure, func(w http.ResponseWriter, call sidecarCall) {
			w.Header().Set(sidecar.HeaderPrice, "50")
			w.WriteHeader(http.StatusPaymentRequired)
		})
		status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltValid), http.MethodGet, "/svc/x/a", nil, nil)
		if configure == nil {
			require.NoError(t, err)
			require.Equal(t, http.StatusBadGateway, status)
			require.Contains(t, body, `"code":"ERR_SIDECAR_UNAVAILABLE"`)
		} else {
			// AuthFetch reports the unsigned public response as a transport error.
			require.ErrorContains(t, err, `(status 502): {"status":"error","code":"ERR_SIDECAR_UNAVAILABLE"`)
		}
		require.Nil(t, capture.offer)
		require.Empty(t, capture.payment())
		require.Len(t, f.stub.recorded(), 1)
		require.Empty(t, f.wallet.internalized())
	}
}

// flakyInsertWallet fails the first insertions as an uncertain wallet answer.
type flakyInsertWallet struct {
	sdkwallet.Interface
	fails atomic.Int32
}

func (w *flakyInsertWallet) InternalizeAction(ctx context.Context, args sdkwallet.InternalizeActionArgs, originator string) (*sdkwallet.InternalizeActionResult, error) {
	if w.fails.Add(-1) >= 0 {
		return nil, errors.New("failed to internalize action: database is locked")
	}
	return w.Interface.InternalizeAction(ctx, args, originator)
}

// A paid side-car request whose insertion was uncertain (503, retry the same
// transaction) is served by the existing BRC-105 recovery path on the retry:
// forwarded once, with the same txid, inserted once and claimed once in the
// prefix journal. Presenting it a third time forwards nothing.
func TestSidecarRecoveryRetryForwardsOnceWithSameTxid(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*sidecar.Entry)
		reply     func(http.ResponseWriter, sidecarCall)
		price     int64
		quotes    int
	}{
		{"fixed", func(e *sidecar.Entry) { e.PriceSats = 410 }, nil, 410, 0},
		{"side-car priced", dynamicPricing(100), quoting("50"), 50, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPaidSidecarFixture(t, tc.configure, tc.reply)
			flaky := &flakyInsertWallet{Interface: f.wallet}
			flaky.fails.Store(1)
			f.srv.paymentGate.brc105.wallet = flaky
			client := payingClient(t, brc105BuiltValid)
			status, _, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status)
			require.Len(t, f.stub.recorded(), tc.quotes)
			payment := capture.payment()
			retry := map[string]string{HeaderBSVPayment: payment}
			status, body, _, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", retry, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, "served", body)
			calls := f.stub.recorded()
			require.Len(t, calls, tc.quotes+1)
			require.Equal(t, sidecar.Caller{IdentityKey: identityHex(t, client), SatoshisPaid: tc.price, Accepted: true,
				Txid: paymentTxid(t, payment)}, verifiedCaller(t, f.secrets, calls[tc.quotes]))
			require.Equal(t, []uint64{uint64(tc.price)}, f.wallet.internalized())

			envelope, err := parseBRC105Payment(payment)
			require.NoError(t, err)
			journal, err := os.ReadFile(f.srv.paymentGate.brc105.prefixes.path)
			require.NoError(t, err)
			claims := 0
			for _, line := range strings.Split(strings.TrimSpace(string(journal)), "\n")[1:] {
				var rec brc105PrefixRecord
				require.NoError(t, decodeBRC105PrefixRecord(line, &rec))
				if rec.Op == "claim" && rec.Prefix == envelope.DerivationPrefix {
					claims++
				}
			}
			require.Equal(t, 1, claims)

			status, _, _, err = f.fetch(t, client, http.MethodGet, "/svc/x/a", retry, nil)
			require.NoError(t, err)
			require.NotEqual(t, http.StatusOK, status)
			require.Len(t, f.stub.recorded(), tc.quotes+1)
		})
	}
}
