package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestStorageRecoversAcrossPaymentTransports(t *testing.T) {
	for _, direction := range []struct {
		name           string
		multipartFirst bool
	}{
		{"header to multipart", false},
		{"multipart to header", true},
	} {
		for _, lifecycle := range []struct {
			name    string
			restart bool
		}{
			{"same process", false},
			{"restart", true},
		} {
			t.Run(direction.name+"/"+lifecycle.name, func(t *testing.T) {
				var cfg ServerConfig
				f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) { cfg = *c })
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
				const upload = `{"fileSize":4,"retentionPeriod":60}`
				payment, _ := stagedMultipartPayment(t, customer, f.client.Transport, "/upload", upload)
				send := func(multipart bool) storageResultReply {
					t.Helper()
					if multipart {
						reply, err := sendStorageMultipartType(t, f, customer, "/upload", payment, upload, "application/json; charset=utf-8")
						require.NoError(t, err)
						return reply
					}
					header := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
					reply, err := fetchStorageResult(t, header, "/upload", upload, payment)
					require.NoError(t, err)
					return reply
				}

				first := send(direction.multipartFirst)
				require.Equal(t, http.StatusServiceUnavailable, first.status, first.body)
				require.Contains(t, first.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
				require.Empty(t, f.wallet.internalized())
				if lifecycle.restart {
					restartStorageResultsFixture(t, f, cfg, config.AllowOpen)
				}
				recovered := send(!direction.multipartFirst)
				require.Equal(t, http.StatusOK, recovered.status, recovered.body)
				assertStorageReplay(t, send(direction.multipartFirst), recovered, nil)
				require.Len(t, f.wallet.internalized(), 1)
			})
		}
	}
}

func TestStorageLegacyRecoveryKeepsExactContentType(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/upload", nil)
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	legacy := brc105RecoveryRecord{Request: brc105RecoveryBindingForType(r, r.Header.Get("Content-Type"))}
	current := brc105RecoveryRecord{Request: brc105RecoveryBinding(r)}
	require.True(t, legacy.matchesRequest(r))
	require.True(t, current.matchesRequest(r))
	r.Header.Set("Content-Type", "application/json")
	require.False(t, legacy.matchesRequest(r))
	require.True(t, current.matchesRequest(r))

	r = httptest.NewRequest(http.MethodPost, "/other", nil)
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	other := brc105RecoveryRecord{Request: brc105RecoveryBinding(r)}
	require.False(t, other.hasStorageBinding())
	r.Header.Set("Content-Type", "application/json")
	require.False(t, other.matchesRequest(r))
}
