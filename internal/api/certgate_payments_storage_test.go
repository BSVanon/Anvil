package api

import (
	"context"
	"net/http"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// A gated storage upload refuses an identity without an admission before the
// challenge; an admitted identity pays the quoted price and is stored.
func TestCertificatePaidStorageUpload(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	admittedKey, _ := ec.NewPrivateKey()
	policy := newPaymentCertificatePolicy(CertificateAdmission{
		Gate: apiCertificateGate(t, admittedKey), PaymentPaths: []string{"/upload"},
	})
	f.srv.paymentCertificates, f.srv.paymentGate.certificates = policy, policy

	stranger := refusingClient{Interface: sdkwallet.NewTestWalletForRandomKey(t), t: t}
	status, answer := storageAuthFetch(t, f, stranger, http.MethodPost, "/upload", map[string]any{"fileSize": 4096, "retentionPeriod": 43200})
	if status != http.StatusForbidden || answer["code"] != "ERR_CERTIFICATE_REQUIRED" {
		t.Fatalf("unadmitted upload = %d %#v", status, answer)
	}
	if paid := f.wallet.internalized(); len(paid) != 0 {
		t.Fatalf("a refused upload settled %v", paid)
	}

	admitted := &brc105BuildingWallet{Interface: sdkwallet.NewTestWallet(t, admittedKey), payer: newBRC121Payer(), mode: brc105BuiltValid}
	data := randomBytes(t, 4096)
	result, err := stockStorageUploader(t, f, admitted).PublishFile(context.Background(),
		sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil || !result.Published {
		t.Fatalf("admitted upload = %+v, %v", result, err)
	}
	if paid := f.wallet.internalized(); len(paid) != 1 {
		t.Fatalf("admitted upload settled %v, want one payment", paid)
	}
}
