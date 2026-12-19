package api

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarBRC105RecoveryPassPreservesOneAttempt(t *testing.T) {
	for _, scenario := range []string{"wallet scan", "startup", "price ceiling lowered"} {
		t.Run(scenario, func(t *testing.T) {
			f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
			pg := f.srv.paymentGate
			// Move the challenge clock back so the prefix will have expired
			// by the time the real scan or startup recovery pass sees it.
			prefixes := pg.brc105.prefixes
			prefixes.mu.Lock()
			prefixes.now = func() time.Time { return time.Now().Add(-2 * brc105PrefixTTL) }
			prefixes.mu.Unlock()
			flaky := &flakyInsertWallet{Interface: f.wallet}
			flaky.fails.Store(1)
			pg.brc105.wallet = flaky
			client := payingClient(t, brc105BuiltValid)
			const path = "/svc/x/a"

			status, _, capture, err := f.fetch(t, client, http.MethodGet, path, nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status)
			require.Len(t, f.stub.recorded(), 1, "only the unpaid quote reached the service")
			require.Empty(t, f.wallet.internalized())

			prefixes.mu.Lock()
			prefixes.now = time.Now
			prefixes.mu.Unlock()
			if scenario == "startup" {
				dir := filepath.Dir(pg.brc105.recovery.dir)
				pg.closeBRC105()
				require.NoError(t, pg.enableBRC105(flaky, dir))
			} else {
				require.NoError(t, prefixes.compactStale())
				pg.RetryBRC105Payments()
			}
			require.Equal(t, []uint64{50}, f.wallet.internalized())
			_, record, found := pg.brc105.recovery.lookup(paymentTxid(t, capture.payment()))
			require.True(t, found)
			require.True(t, record.Inserted)
			pg.brc105.recovery.mu.Lock()
			pg.brc105.recovery.count = brc105RecoveryCapacity
			pg.brc105.recovery.mu.Unlock()

			if scenario == "price ceiling lowered" {
				entry, ok := f.srv.sidecars.Get("x")
				require.True(t, ok)
				entry.MaxPriceSats = 40
				require.NoError(t, f.srv.sidecars.Set(entry))
				require.Eventually(t, func() bool { return f.srv.sidecars.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
			}

			headers := map[string]string{HeaderBSVPayment: capture.payment()}
			status, body, _, err := f.fetch(t, client, http.MethodGet, path, headers, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, body)
			require.Equal(t, []uint64{50}, f.wallet.internalized())
			calls := f.stub.recorded()
			require.Len(t, calls, 2)
			require.Equal(t, sidecar.Caller{IdentityKey: identityHex(t, client), SatoshisPaid: 50, Accepted: true,
				Txid: paymentTxid(t, capture.payment())}, verifiedCaller(t, f.secrets, calls[1]))
			require.Zero(t, brc105PendingCount(t, pg))

			status, _, _, err = f.fetch(t, client, http.MethodGet, path, headers, nil)
			if err == nil {
				require.NotEqual(t, http.StatusOK, status)
			}
			require.Len(t, f.stub.recorded(), 2)
		})
	}
}

func TestSidecarBRC105OverpaymentAboveCeilingSignsActualAmount(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(50), quoting("50"))
	status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltOverpaid), http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, body)
	require.NotNil(t, capture.offer)
	require.Equal(t, "50", capture.offer.Header.Get(headerBRC105Sats))
	require.Equal(t, []uint64{51}, f.wallet.internalized())
	calls := f.stub.recorded()
	require.Len(t, calls, 2)
	caller := verifiedCaller(t, f.secrets, calls[1])
	require.True(t, caller.Accepted)
	require.EqualValues(t, 51, caller.SatoshisPaid)
	require.Equal(t, paymentTxid(t, capture.payment()), caller.Txid)
}

func TestSidecarBRC121RecoversAtAcceptedPriceOnlyOnOriginalService(t *testing.T) {
	fix, srv, original, secrets := newPublicPaymentSidecar(t, nil)
	replacement := newSidecarStub(t, nil)
	fix.pg.brc121.beforeRecord = func() error { return errors.New("recording interrupted") }
	payment := fix.payment(t, 7, brc121Pay{})
	const path = "/svc/x/a"
	first := serveSidecarPaymentTest(srv, path, "", payment)
	require.Equal(t, http.StatusServiceUnavailable, first.Code)
	require.Contains(t, first.Body.String(), codeBRC121PaymentKept)
	entry, ok := srv.sidecars.Get("x")
	require.True(t, ok)
	entry.PriceSats, entry.Upstream = 8, replacement.server.URL
	require.NoError(t, srv.sidecars.Set(entry))
	require.Eventually(t, func() bool { return srv.sidecars.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
	fix.pg.brc121.beforeRecord = nil
	incompatible := serveSidecarPaymentTest(srv, path, "", payment)
	require.Equal(t, http.StatusPaymentRequired, incompatible.Code)
	require.Empty(t, replacement.recorded())
	require.Empty(t, original.recorded())
	recorded, _ := fix.wallet.recorded()
	require.Zero(t, recorded)

	entry.Upstream = original.server.URL
	require.NoError(t, srv.sidecars.Set(entry))
	require.Eventually(t, func() bool { return srv.sidecars.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
	fillSidecarBRC121Journal(fix.pg.brc121.journal)
	paid := serveSidecarPaymentTest(srv, path, "", payment)
	require.Equal(t, http.StatusOK, paid.Code, paid.Body.String())
	calls := original.recorded()
	require.Len(t, calls, 1)
	caller := verifiedCaller(t, secrets, calls[0])
	require.True(t, caller.Accepted)
	require.EqualValues(t, 7, caller.SatoshisPaid)
	recorded, _ = fix.wallet.recorded()
	require.Equal(t, 1, recorded)
	replay := serveSidecarPaymentTest(srv, path, "", payment)
	require.NotEqual(t, http.StatusOK, replay.Code)
	require.Len(t, original.recorded(), 1)
}

func TestSidecarPaymentDrainsOnRetiredGeneration(t *testing.T) {
	fix, srv, stub, secrets := newPublicPaymentSidecar(t, nil)
	entry, ok := srv.sidecars.Get("x")
	require.True(t, ok)
	fix.pg.brc121.afterClaim = func() {
		entry.Description = "Edited during settlement"
		if err := srv.sidecars.Set(entry); err != nil {
			t.Error(err)
		}
	}
	w := serveSidecarPaymentTest(srv, "/svc/x/a", "", fix.payment(t, 7, brc121Pay{}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	calls := stub.recorded()
	require.Len(t, calls, 1)
	require.True(t, verifiedCaller(t, secrets, calls[0]).Accepted)
}
