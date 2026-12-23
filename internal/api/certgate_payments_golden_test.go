package api

import (
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// Rule 8: with [certgate.payments] paths empty, a node with a certificate
// gate answers discovery and doctor byte for byte as the golden fixtures
// recorded before the key existed.
func TestCertificatePaidPathsEmptyMatchGoldenFixtures(t *testing.T) {
	subject, _ := ec.NewPrivateKey()
	gate := apiCertificateGate(t, subject)
	for _, admission := range []CertificateAdmission{
		{Gate: gate},
		{Gate: gate, PaymentPaths: []string{}},
	} {
		for _, tc := range []struct{ name, storageAllow string }{
			{"gateway", ""}, {"paid_storage", config.AllowOpen},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := gatewayDiscoveryFixture(t, "", tc.storageAllow, admission)
				want, err := os.ReadFile("testdata/x402_default_relay_" + tc.name + "_4c46c4c2.json")
				require.NoError(t, err)
				require.Equal(t, string(want), string(gatewayDiscoveryBody(t, srv)))
			})
		}
		srv := gatewayDiscoveryFixture(t, "", config.AllowOpen, admission)
		want, err := os.ReadFile("testdata/gateway_doctor_paid_storage_4c46c4c2.jsonl")
		require.NoError(t, err)
		require.Equal(t, string(want), string(gatewayDiscoveryRows(t, srv)))
		require.Empty(t, doctorCertificateRows(t, srv))
		require.Nil(t, srv.paymentCertificates)
	}
}
