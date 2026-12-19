package api

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/stretchr/testify/require"
)

func fillDirectRecoveryStore(store *directPaymentRecoverySet, now time.Time) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := uint64(0); len(store.entries) < store.capacity; i++ {
		var id chainhash.Hash
		binary.LittleEndian.PutUint64(id[:], i)
		if _, exists := store.entries[id]; !exists {
			store.entries[id] = directPaymentRecovery{at: now}
		}
	}
}

func TestDiscoveryPreservesOrdinaryDirectPaymentRetryAtExpiry(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	srv := testServer(t)
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	addSidecar(t, srv, "paid", func(entry *sidecar.Entry) { entry.PriceSats, entry.Auth = 7, "none" })
	now := time.Unix(1_800_000_000, 0)
	posts := 0
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		posts++
		if posts == 2 {
			// The ordinary retry has adopted its record. Discovery observes
			// that record expiring before ARC sends another uncertain answer.
			now = now.Add(time.Second)
			require.NotEmpty(t, listedSidecars(t, srv))
		}
		if posts <= 2 {
			return statusResponse(txid, "STORED", 0), nil
		}
		return recoveryHTTPResponse(462, "duplicate"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	srv.paymentGate = pg
	pg.recoveries.now = func() time.Time { return now }
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	require.Equal(t, http.StatusServiceUnavailable, first.Code)
	require.Equal(t, codePaymentSubmitUncertain, codeOf(t, first))

	now = now.Add(pg.recoveries.window - time.Second)
	fillDirectRecoveryStore(pg.recoveries, now)
	require.Empty(t, listedSidecars(t, srv))
	retry := serveDirectRecovery(pg, "/stats", ef, &runs)
	require.Equal(t, http.StatusServiceUnavailable, retry.Code, retry.Body.String())
	require.Equal(t, "1", retry.Header().Get("Retry-After"))
	now = now.Add(time.Second)

	recovered := serveDirectRecovery(pg, "/stats", ef, &runs)
	require.Equal(t, http.StatusOK, recovered.Code, recovered.Body.String())
	require.EqualValues(t, 1, runs.Load())
	replay := serveDirectRecovery(pg, "/stats", ef, &runs)
	require.Equal(t, http.StatusPaymentRequired, replay.Code)
	require.Equal(t, codePaymentReplayed, codeOf(t, replay))
	require.EqualValues(t, 1, runs.Load())
}

func TestAdminDoctorPaymentApplicabilitySurvivesFullStores(t *testing.T) {
	for _, method := range []string{"prefix", "direct"} {
		t.Run(method, func(t *testing.T) {
			f := newPaidSidecarFixture(t, func(entry *sidecar.Entry) {
				if method == "prefix" {
					dynamicPricing(100)(entry)
				} else {
					entry.PriceSats, entry.Auth = 7, "none"
				}
			}, nil)
			f.srv.SetStorage(nil, f.store.Options())
			f.srv.authToken = "token"
			f.srv.admin.cfg.Doctor = doctor.Inputs{Configured: true, ConfigLoaded: true}
			pg := f.srv.paymentGate
			if method == "direct" {
				pg.arcClient = usePaymentTransport(t, nil)
			}
			report := func() []doctor.Result {
				t.Helper()
				w := tokenAdminRequest(f.srv, http.MethodGet, "/admin/doctor", "token", "")
				require.Equal(t, http.StatusOK, w.Code)
				var body struct{ Results []doctor.Result }
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				return body.Results
			}
			before := report()
			arcBefore := doctorResultByID(t, before, "payment_paths.arc_enabled")
			require.NotEqual(t, doctor.StatusSkipped, arcBefore.Status)
			assertDoctorStatus(t, before, "x402.discovery", doctor.StatusOK)
			if method == "prefix" {
				store := pg.brc105.prefixes
				store.mu.Lock()
				expires := store.now().Add(brc105PrefixTTL)
				for i := range brc105PrefixCapacity {
					store.entries[fmt.Sprintf("prefix-%d", i)] = brc105PrefixEntry{expires: expires, identity: "other"}
				}
				store.mu.Unlock()
			} else {
				fillDirectRecoveryStore(pg.recoveries, pg.recoveries.now())
			}
			require.Empty(t, listedSidecars(t, f.srv))
			require.True(t, f.srv.adminDoctorInputs().PaymentsConfigured)
			after := report()
			require.Equal(t, arcBefore, doctorResultByID(t, after, "payment_paths.arc_enabled"))
			discovery := doctorResultByID(t, after, "x402.discovery")
			require.Equal(t, doctor.StatusFail, discovery.Status)
			require.Equal(t, true, discovery.Fields["enabled"])
			require.Equal(t, false, discovery.Fields["present"])
			assertDoctorStatus(t, after, "payment_paths.discovery", doctor.StatusWarn)
		})
	}
}
