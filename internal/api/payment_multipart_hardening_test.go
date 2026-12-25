package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

var sdk411Transports = [][2]string{{"header", "multipart"}, {"multipart", "header"}}

// Fix 1 item 4a: when the durable recovery save fails after the offer (the
// directory became unwritable), /broadcast and POST /data answer 503
// ERR_PAYMENT_RECORDING with Retry-After, on either transport, as storage does.
func TestRecoverySaveFailureCarriesRetryAfter(t *testing.T) {
	for _, id := range sdk411OptedRoutes {
		for _, pair := range sdk411Transports {
			t.Run(id+"/"+pair[0], func(t *testing.T) {
				f, node := newSDK411Fixture(t)
				v := sdk411VectorOf(t, id, pair[0])
				customer := payingClient(t, brc105BuiltValid)
				client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
				offer := client.send(v.Steps[0])
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
				dir := f.srv.paymentGate.brc105.recovery.dir
				require.NoError(t, os.Chmod(dir, 0o500))
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				failed := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
				require.Equal(t, http.StatusServiceUnavailable, failed.status, failed.body)
				require.Contains(t, failed.body, "ERR_PAYMENT_RECORDING")
				require.NotEmpty(t, failed.header.Get("Retry-After"))
				require.Zero(t, node.inserted.Load())
				require.NoError(t, os.Chmod(dir, 0o700))
				served := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
				require.Equal(t, http.StatusOK, served.status, "the identical retry is served once the store records: %s", served.body)
			})
		}
	}
}

// Fix 1 item 4b: with [certgate.payments] listing /broadcast and POST /data,
// a payment the node recorded while its payer was admitted may finish after a
// revocation, as on storage: the started attempt is what the payment bought.
// It finishes on either transport. Anything else gets the certificate refusal.
func TestCertificateRecordedAttemptFinishesOnOptedRoutes(t *testing.T) {
	for _, id := range sdk411OptedRoutes {
		for _, pair := range sdk411Transports {
			t.Run(id+"/"+pair[0]+"-first", func(t *testing.T) {
				f, node := newSDK411Fixture(t)
				customer := payingClient(t, brc105BuiltValid)
				gate, revoke := revocableIdentityGate(t, identityOf(t, customer))
				f.srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{Gate: gate, PaymentPaths: []string{"/broadcast", "/data"}}))
				first, second := sdk411VectorOf(t, id, pair[0]), sdk411VectorOf(t, id, pair[1])
				client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
				offer := client.send(first.Steps[0])
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
				node.failNext.Store(true)
				pending := client.send(first.Steps[1].withPayment(t, *first.Payment, payment))
				require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
				revoke()

				fresh := client.send(first.Steps[0])
				requireCoded(t, certPaidResponse{status: fresh.status, header: fresh.header, body: fresh.body}, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
				recovered := client.send(second.Steps[1].withPayment(t, *second.Payment, payment))
				require.Equal(t, http.StatusOK, recovered.status, recovered.body)
				require.EqualValues(t, 1, node.inserted.Load())
				again := client.send(first.Steps[1].withPayment(t, *first.Payment, payment))
				requireCoded(t, certPaidResponse{status: again.status, header: again.header, body: again.body}, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
			})
		}
	}
}

// Fix 1 item 6: /broadcast repriced to 0 between the offer and the paid retry.
// The route takes no payment at price 0 (a zero-priced /broadcast must never
// serve an unauthenticated caller), so the payment cannot be settled: both
// transports get the same refusal and nothing is inserted. See the claims.
func TestBroadcastRepricedToZeroAnswersBothTransportsAlike(t *testing.T) {
	f, node := newSDK411Fixture(t)
	customer := payingClient(t, brc105BuiltValid)
	client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
	header, multipart := sdk411VectorOf(t, "broadcast-raw", "header"), sdk411VectorOf(t, "broadcast-raw", "multipart")
	offer := client.send(header.Steps[0])
	require.Equal(t, http.StatusPaymentRequired, offer.status)
	payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
	f.srv.paymentGate.endpointPrices["/broadcast"] = 0
	viaHeader := client.send(header.Steps[1].withPayment(t, *header.Payment, payment))
	viaMultipart := client.send(multipart.Steps[1].withPayment(t, *multipart.Payment, payment))
	require.Equal(t, http.StatusForbidden, viaHeader.status, viaHeader.body)
	require.Equal(t, viaHeader.status, viaMultipart.status)
	require.Equal(t, viaHeader.body, viaMultipart.body)
	require.Zero(t, node.inserted.Load())
}

// activeTipCredential tracks a tip, so POST /broadcast runs its tip reader.
type activeTipCredential struct{}

func (activeTipCredential) Active() bool { return true }
func (activeTipCredential) SpendsTip(*transaction.Transaction) (string, string, bool) {
	return "", "", false
}
func (activeTipCredential) VerifyTipUpdate(context.Context, *beefnorm.BEEF, string, string) (func(bool) bool, error) {
	return nil, errors.New("no tip")
}

// Fix 1 item 5: with tip tracking active, a BRC-118 payment form on
// /broadcast is never buffered by the tip reader. Only its fixed first-part
// prefix is read before the BRC-31 bound, which refuses an oversized signed
// form unread; an unsigned one gets its offer unread.
func TestTipReaderNeverBuffersAPaymentForm(t *testing.T) {
	f, _ := newSDK411Fixture(t)
	f.srv.SetTipCredential(activeTipCredential{}, nil)
	const boundary = "----BsvPaymentabc"
	prefix := "--" + boundary + "\r\n" + brc105PaymentPart
	const rest = 40 << 20 // over /broadcast's 32 MiB bound and the 10 MiB tip read
	for _, signed := range []bool{true, false} {
		counted := &brc31CountingReader{remaining: rest}
		req := httptest.NewRequest(http.MethodPost, "https://storage.invalid/broadcast", io.MultiReader(strings.NewReader(prefix), counted))
		req.ContentLength = int64(len(prefix)) + rest
		if signed {
			setUnsignedBRC31Headers(req)
		}
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		if signed {
			require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		} else {
			require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
		}
		require.LessOrEqual(t, counted.read.Load(), int64(1), "signed=%v: bytes past the prefix were buffered", signed)
	}
}
