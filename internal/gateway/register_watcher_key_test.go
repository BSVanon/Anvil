package gateway

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// A gateway registration admitted through the real spend watcher: the
// watcher reports the certificate's revocation outpoint spent under its own
// "txid_vout" key, the spend verifier passes, and the registration is
// removed and the identity refused without waiting for the recheck.
func TestWatcherReportedSpendRemovesRegistrations(t *testing.T) {
	unspent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound) // WhatsOnChain's unspent answer
	}))
	t.Cleanup(unspent.Close)
	watch := spendwatch.New(spendwatch.Config{WoCBase: unspent.URL, RequestGap: time.Millisecond})
	subject, _ := ec.NewPrivateKey()
	certifier, _ := ec.NewPrivateKey()
	typeBytes := make([]byte, 32)
	for i := range typeBytes {
		typeBytes[i] = 8
	}
	typ := base64.StdEncoding.EncodeToString(typeBytes)
	outpoint := &transaction.Outpoint{Txid: chainhash.HashH([]byte("registration watcher key")), Index: 2}
	gate, err := certgate.New(certgate.Config{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())}, Types: []string{typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: watch,
	})
	if err != nil {
		t.Fatal(err)
	}
	cert := &certificates.Certificate{
		Type: wallet.StringBase64(typ), SerialNumber: wallet.StringBase64(base64.StdEncoding.EncodeToString(make([]byte, 32))),
		Subject: *subject.PubKey(), Certifier: *certifier.PubKey(), RevocationOutpoint: outpoint,
		Fields: map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{},
	}
	signer, _ := wallet.NewCompletedProtoWallet(certifier)
	if err := cert.Sign(t.Context(), signer); err != nil {
		t.Fatal(err)
	}
	if err := gate.Verify(t.Context(), subject.PubKey(), certificates.NewVerifiableCertificate(cert, nil)); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	registrationPath := filepath.Join(dir, "registrations.conf")
	r := NewRegistrar(filepath.Join(dir, "operator.conf"), registrationPath, "", gate, nil)
	identity := hex.EncodeToString(subject.PubKey().Compressed())
	if _, _, err := r.register(identity, "watched.example"); err != nil {
		t.Fatal(err)
	}
	gate.SetSpendVerifier(func(context.Context, string, string) (int, error) { return 0, nil })
	watch.Hint(outpoint.String(), strings.Repeat("c", 64))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(registrationPath)
		if readErr == nil && !strings.Contains(string(raw), "watched.example") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	raw, err := os.ReadFile(registrationPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "watched.example") {
		t.Fatal("the watcher's reported spend left the identity's registration")
	}
	if gate.Admitted(t.Context(), identity) || gate.AdmissionState(t.Context(), identity) != certgate.AdmissionRevoked {
		t.Fatal("the watcher's reported spend left the identity admitted")
	}
}
