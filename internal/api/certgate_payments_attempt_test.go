package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// recordedAttempt is a storage upload whose BRC-105 payment the node
// recorded while its payer was admitted, but whose insertion was
// interrupted (its attempt kept for a retry), followed by a revocation.
type recordedAttempt struct {
	f        *storageUploadFixture
	cfg      ServerConfig
	customer *brc105BuildingWallet
	client   *authhttp.AuthFetch
	payment  string
	policy   *paymentCertificatePolicy
}

const recordedAttemptUpload = `{"fileSize":4,"retentionPeriod":60}`

func newRecordedAttempt(t *testing.T) *recordedAttempt {
	t.Helper()
	a := &recordedAttempt{}
	a.f = newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { a.cfg = *c })
	a.f.srv.paymentGate.brc105.wallet = &brc105ScriptedWallet{
		Interface: a.f.wallet,
		settle: func(call int, args wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
			if call == 1 {
				return nil, errors.New("insertion interrupted")
			}
			return a.f.wallet.InternalizeAction(t.Context(), args, "")
		},
	}
	a.customer = payingClient(t, brc105BuiltValid)
	gate, revoke := revocableIdentityGate(t, identityOf(t, a.customer))
	a.policy = newPaymentCertificatePolicy(CertificateAdmission{Gate: gate, PaymentPaths: []string{"/upload"}})
	a.f.srv.usePaymentCertificates(a.policy)
	a.payment, _ = stagedMultipartPayment(t, a.customer, a.f.client.Transport, "/upload", recordedAttemptUpload)
	a.client = authhttp.New(a.customer, authhttp.WithHttpClient(a.f.client), authhttp.WithoutLogging())
	first, err := fetchStorageResult(t, a.client, "/upload", recordedAttemptUpload, a.payment)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, first.status, first.body)
	require.Contains(t, first.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
	require.Empty(t, a.f.wallet.internalized())
	revoke()
	return a
}

// rewriteRecord changes the attempt's recovery record on disk.
func (a *recordedAttempt) rewriteRecord(t *testing.T, change func(*brc105RecoveryRecord)) {
	t.Helper()
	recovery := a.f.srv.paymentGate.brc105.recovery
	names, err := recovery.pending()
	require.NoError(t, err)
	require.Len(t, names, 1)
	rec, err := recovery.read(names[0])
	require.NoError(t, err)
	change(&rec)
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(recovery.dir, names[0]), data, 0o600))
	_, reread, ok := recovery.lookup(rec.TxID)
	require.True(t, ok, "the rewritten record must stay readable")
	require.Equal(t, rec.Request, reread.Request)
}

func (a *recordedAttempt) requireRefused(t *testing.T, client *authhttp.AuthFetch, body, code string) {
	t.Helper()
	settled, reserved := len(a.f.wallet.internalized()), a.f.store.Status().Reserved
	got, err := fetchStorageResult(t, client, "/upload", body, a.payment)
	require.NoError(t, err)
	requireCoded(t, certPaidResponse{status: got.status, header: got.header, body: got.body}, http.StatusForbidden, code)
	require.Len(t, a.f.wallet.internalized(), settled, "a refused retry reached settlement")
	require.Equal(t, reserved, a.f.store.Status().Reserved, "a refused retry reserved storage")
}

// Item 4: the recorded-attempt exception applies only after the checks the
// payment step makes (request binding, expiry, authenticated payer, used
// prefix and txid). A retry that does not match keeps its certificate
// refusal; the matching retry still completes the one attempt.
func TestCertificateRecordedAttemptExceptionChecksEverythingFirst(t *testing.T) {
	t.Run("a different request", func(t *testing.T) {
		a := newRecordedAttempt(t)
		a.requireRefused(t, a.client, `{"fileSize":5,"retentionPeriod":60}`, "ERR_CERTIFICATE_REVOKED")
		recovered, err := fetchStorageResult(t, a.client, "/upload", recordedAttemptUpload, a.payment)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recovered.status, recovered.body)
		require.Len(t, a.f.wallet.internalized(), 1)
	})

	t.Run("another payer", func(t *testing.T) {
		a := newRecordedAttempt(t)
		other := authhttp.New(payingClient(t, brc105BuiltValid), authhttp.WithHttpClient(a.f.client), authhttp.WithoutLogging())
		a.requireRefused(t, other, recordedAttemptUpload, "ERR_CERTIFICATE_REQUIRED")
	})

	t.Run("a legacy record with no request binding", func(t *testing.T) {
		a := newRecordedAttempt(t)
		a.rewriteRecord(t, func(rec *brc105RecoveryRecord) { rec.Request = "" })
		a.requireRefused(t, a.client, recordedAttemptUpload, "ERR_CERTIFICATE_REVOKED")
	})

	t.Run("an expired record", func(t *testing.T) {
		a := newRecordedAttempt(t)
		a.rewriteRecord(t, func(rec *brc105RecoveryRecord) {
			rec.Inserted, rec.Expires = true, time.Now().Add(-time.Minute).Unix()
		})
		a.requireRefused(t, a.client, recordedAttemptUpload, "ERR_CERTIFICATE_REVOKED")
	})
}

// Item 4: a zero quote takes no payment step, so a recorded payment gives
// it no exception: without an admission the free upload is refused.
func TestCertificateZeroQuoteStorageGetsNoRecordedAttemptException(t *testing.T) {
	a := newRecordedAttempt(t)
	opts := a.f.store.Options()
	opts.PricePerGBMonthSats = 0
	// The restarted node's recovery pass may complete the recorded
	// insertion itself; the retry below must not be served for it.
	restartStorageResultsWithOptions(t, a.f, a.cfg, opts, config.AllowOpen)
	require.NotNil(t, a.f.srv.paymentGate, "the payment gate must stay active")
	a.f.srv.usePaymentCertificates(a.policy)
	client := authhttp.New(a.customer, authhttp.WithHttpClient(a.f.client), authhttp.WithoutLogging())
	a.requireRefused(t, client, recordedAttemptUpload, "ERR_CERTIFICATE_REVOKED")
}
