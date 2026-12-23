package api

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/relay"
)

// A gated /relay/q requires the admission on the free allowance too, before
// the request body is read or anything is relayed.
func TestCertificatePaidRelayGatesTheFreeAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, http.Header{"Content-Type": {"text/plain"}}, "ok"))
	srv, ts := newRelayServer(t, relay.Options{})
	admitted, _, admittedWallet := newKeyWallet(t)
	srv.paymentCertificates = newPaymentCertificatePolicy(CertificateAdmission{
		Gate: apiCertificateGate(t, admitted), PaymentPaths: []string{"/relay/q"},
	})
	_, _, stranger := newKeyWallet(t)
	authRelay(t, stranger, ts.URL, relayTestDestination, "hello", nil).codeIs(t, http.StatusForbidden, "ERR_CERTIFICATE_REQUIRED")
	if stub.count() != 0 {
		t.Fatalf("a refused relay reached its destination %d times", stub.count())
	}
	if _, body := authRelay(t, admittedWallet, ts.URL, relayTestDestination, "hello", nil).envelope(t); body != "ok" || stub.count() != 1 {
		t.Fatalf("admitted relay body %q, destination calls %d", body, stub.count())
	}
}
