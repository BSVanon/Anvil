package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// revocableIdentityGate admits subject with one revocable certificate and
// returns the gate and a revoke that fires a verified spend of its
// revocation outpoint, as the spend watcher does.
func revocableIdentityGate(t *testing.T, subject *ec.PublicKey) (*certgate.Gate, func()) {
	t.Helper()
	certifier, _ := ec.NewPrivateKey()
	typ := base64.StdEncoding.EncodeToString(bytesRepeat(7, 32))
	watcher := &paidCertWatcher{}
	gate, err := certgate.New(certgate.Config{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())}, Types: []string{typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: watcher,
	})
	require.NoError(t, err)
	outpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte("storage replay revocation")), Index: 0}
	cert := &certificates.Certificate{
		Type: wallet.StringBase64(typ), SerialNumber: wallet.StringBase64(base64.StdEncoding.EncodeToString(make([]byte, 32))),
		Subject: *subject, Certifier: *certifier.PubKey(), RevocationOutpoint: outpoint,
		Fields: map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{},
	}
	signer, _ := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, cert.Sign(t.Context(), signer))
	require.NoError(t, gate.Verify(t.Context(), subject, certificates.NewVerifiableCertificate(cert, nil)))
	return gate, func() {
		t.Helper()
		done := make(chan struct{}, 1)
		gate.OnRevoke("storage-replay-test", func(string) { done <- struct{}{} })
		gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, nil })
		watcher.mu.Lock()
		onSpent := watcher.onSpent
		watcher.mu.Unlock()
		onSpent(outpoint.String(), "spender")
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the verified spend did not revoke the admission")
		}
	}
}

func bytesRepeat(value byte, count int) []byte {
	b := make([]byte, count)
	for i := range b {
		b[i] = value
	}
	return b
}

func identityOf(t *testing.T, w wallet.Interface) *ec.PublicKey {
	t.Helper()
	result, err := w.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	require.NoError(t, err)
	return result.PublicKey
}

// Item 3: on storage /upload, which replays the original result for an
// identical settled payment, a payer who paid while admitted and retries
// after a revocation gets the original result; a new, unpaid request is
// refused as revoked.
func TestCertificateRevokedPayerGetsTheStoredUploadResult(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	gate, revoke := revocableIdentityGate(t, identityOf(t, customer))
	f.srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{Gate: gate, PaymentPaths: []string{"/upload"}}))
	drop := &captureStorageResult{base: f.client.Transport, drop: true}
	capture := &captureStorageResult{base: f.client.Transport}
	dropping := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: drop}), authhttp.WithoutLogging())
	receiving := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	const upload = `{"fileSize":4,"retentionPeriod":60}`
	if _, err := fetchStorageResult(t, dropping, "/upload", upload, ""); err == nil || drop.payment == "" || drop.reply.status != http.StatusOK {
		t.Fatal("the paid upload reply was not dropped")
	}
	revoke()
	_, err := fetchStorageResult(t, receiving, "/upload", upload, drop.payment)
	assertStorageReplay(t, capture.reply, drop.reply, err)
	require.Len(t, f.wallet.internalized(), 1)

	fresh, err := fetchStorageResult(t, receiving, "/upload", `{"fileSize":5,"retentionPeriod":60}`, "")
	require.NoError(t, err)
	requireCoded(t, certPaidResponse{status: fresh.status, header: fresh.header, body: fresh.body}, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
	require.Len(t, f.wallet.internalized(), 1)
}

// Item 3: a payment the node settled but could not finish recording (its
// attempt kept for a retry) is served to the identical retry after a
// revocation, as the no-refund rule's recovery path serves it; the payment
// is never settled twice, and a new, unpaid request is refused as revoked.
func TestCertificateRevokedPayerRetriesItsRecordedAttempt(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	f.srv.paymentGate.brc105.wallet = &brc105ScriptedWallet{
		Interface: f.wallet,
		settle: func(call int, args wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
			if call == 1 {
				return nil, errors.New("insertion interrupted")
			}
			return f.wallet.InternalizeAction(t.Context(), args, "")
		},
	}
	customer := payingClient(t, brc105BuiltValid)
	gate, revoke := revocableIdentityGate(t, identityOf(t, customer))
	f.srv.usePaymentCertificates(newPaymentCertificatePolicy(CertificateAdmission{Gate: gate, PaymentPaths: []string{"/upload"}}))
	const upload = `{"fileSize":4,"retentionPeriod":60}`
	payment, _ := stagedMultipartPayment(t, customer, f.client.Transport, "/upload", upload)
	client := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	first, err := fetchStorageResult(t, client, "/upload", upload, payment)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, first.status, first.body)
	require.Contains(t, first.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
	require.Empty(t, f.wallet.internalized())

	revoke()
	recovered, err := fetchStorageResult(t, client, "/upload", upload, payment)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recovered.status, recovered.body)
	require.Len(t, f.wallet.internalized(), 1)

	refused, err := fetchStorageResult(t, client, "/upload", `{"fileSize":6,"retentionPeriod":60}`, "")
	require.NoError(t, err)
	requireCoded(t, certPaidResponse{status: refused.status, header: refused.header, body: refused.body}, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
	require.Len(t, f.wallet.internalized(), 1)
}
