package api

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestStorageUploadAdmissionPrecedesCapacityAndPrice(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     string
		operator bool
		size     int
		status   int
	}{
		{"full/restricted stranger", "operator", false, 2048, http.StatusForbidden},
		{"full/restricted operator", "operator", true, 2048, http.StatusInsufficientStorage},
		{"full/default-open stranger", "", false, 2048, http.StatusInsufficientStorage},
		{"room/restricted stranger", "operator", false, 512, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageUploadFixtureConfigured(t, nil, func(o *filestorage.Options) {
				o.MaxBytes = 4096
				o.MaxObjectBytes = 4096
				o.PricePerGBMonthSats = -1 // Reaching pricing would fail.
			})
			if tc.mode != "" {
				f.srv.SetStorageAccess(tc.mode, nil)
			}
			_, err := f.store.Reserve(3072, 60, time.Hour)
			require.NoError(t, err)
			expired, err := f.store.Reserve(1024, 60, time.Minute)
			require.NoError(t, err)
			f.clock.Advance(2 * time.Minute)

			_, _, caller := newKeyWallet(t)
			if tc.operator {
				caller = f.operator
			}
			status, answer := storageAuthFetch(t, f, caller, http.MethodPost, "/upload",
				map[string]any{"fileSize": tc.size, "retentionPeriod": 60})
			require.Equal(t, tc.status, status, "%v", answer)
			if status == http.StatusForbidden {
				assertStorageIdentityRefused(t, status, answer)
			} else {
				require.Equal(t, "ERR_STORAGE_FULL", answer["code"])
			}
			// Rewind so Reservation observes any entry the request left behind.
			f.clock.Advance(-2 * time.Minute)
			_, kept := f.store.Reservation(expired.ID)
			require.Equal(t, tc.status == http.StatusForbidden, kept, "expired reservation retained")
		})
	}
}

func TestStorageRenewKeepsAdmissionWhenOperatorKeyIsRemoved(t *testing.T) {
	var removeOperator atomic.Pointer[adminState]
	f := newStorageUploadFixtureConfigured(t, nil, func(o *filestorage.Options) {
		o.PricePerGBMonthSats = paidStorageRate
		now := o.Now
		o.Now = func() time.Time {
			// FindByHash reads the clock after the handler admits the caller.
			if admin := removeOperator.Swap(nil); admin != nil {
				admin.replaceOperatorKeys(nil)
			}
			return now()
		}
	})
	obj, uhrpURL := uploadStorageObjectAs(t, f, f.operator, randomBytes(t, 4096), 43200)
	_, operatorKey, operator := newKeyWallet(t)
	f.srv.admin.replaceOperatorKeys([]string{operatorKey})
	f.srv.SetStorageAccess("operator", nil)
	removeOperator.Store(f.srv.admin)

	status, answer := renewAs(t, f, operator, uhrpURL, 43200)
	require.Empty(t, f.srv.admin.keys())
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, float64(0), answer["amount"])
	require.Equal(t, float64(obj.Expiry+43200*60), answer["newExpiryTime"])

	status, answer = renewAs(t, f, operator, uhrpURL, 43200)
	assertStorageIdentityRefused(t, status, answer)
}

func TestStorageOperatorAccessRefusesBeforeReservationOrPayment(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	f.srv.authToken = "token"
	outsider := payingClient(t, brc105BuiltValid)
	_, obj, uhrpURL := paidUpload(t, f, outsider, randomBytes(t, 4096))
	f.srv.SetStorageAccess("operator", nil)

	_, hold, err := f.store.ReserveRenewal(t.Context(), obj.ID)
	require.NoError(t, err)

	paid := f.wallet.internalized()
	before := f.store.Status()
	charged := 0
	f.srv.beforeStorageCharge = func() { charged++ }
	refusedBefore := counters.Default.Operator().Families["storage_refused"].Total
	capture := &brc105CaptureTransport{base: f.client.Transport}
	f.client.Transport = capture
	upload := map[string]any{"fileSize": 4096, "retentionPeriod": 43200}
	status, answer := storageAuthFetch(t, f, outsider, http.MethodPost, "/upload", upload)
	assertStorageIdentityRefused(t, status, answer)
	status, headers, answer := renewFetch(t, f, outsider, uhrpURL, 43200)
	hold.Release()
	assertStorageIdentityRefused(t, status, answer)
	require.Empty(t, headers.Get("Retry-After"))
	require.Equal(t, refusedBefore+2, counters.Default.Operator().Families["storage_refused"].Total)
	require.Equal(t, before, f.store.Status())

	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", upload)
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, float64(0), answer["amount"])
	status, answer = renewAs(t, f, f.operator, uhrpURL, 43200)
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, float64(0), answer["amount"])

	for path, payload := range map[string]any{
		"/upload": upload,
		"/renew":  map[string]any{"uhrpUrl": uhrpURL, "additionalMinutes": 43200},
	} {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		token := tokenAdminRequest(f.srv, http.MethodPost, path, "token", string(raw))
		require.Equal(t, http.StatusOK, token.Code, token.Body.String())
		require.Contains(t, token.Body.String(), `"amount":0`)
	}
	require.Empty(t, capture.challenge())
	require.Empty(t, capture.payment())
	require.Equal(t, paid, f.wallet.internalized())
	require.Zero(t, charged)
}

func assertStorageIdentityRefused(t *testing.T, status int, answer map[string]any) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, status, "%v", answer)
	require.Equal(t, "ERR_STORAGE_NOT_ALLOWED", answer["code"])
	require.Equal(t, "This node does not offer storage to this identity.", answer["description"])
}

func TestStorageListedAccessChargesOnlyAdmittedCustomers(t *testing.T) {
	for _, rate := range []int64{paidStorageRate, 0} {
		name := "paid"
		if rate == 0 {
			name = "free"
		}
		t.Run(name, func(t *testing.T) {
			f := newPaidStorageFixture(t, rate)
			paying := payingClient(t, brc105BuiltValid)
			identity, err := paying.GetPublicKey(t.Context(), sdkwallet.GetPublicKeyArgs{IdentityKey: true}, "")
			require.NoError(t, err)
			f.srv.SetStorageAccess("listed", []string{identity.PublicKey.ToDERHex()})
			capture := &brc105CaptureTransport{base: f.client.Transport}
			f.client.Transport = capture
			var client sdkwallet.Interface = paying
			if rate == 0 {
				client = refusingClient{Interface: paying, t: t}
			}
			data := randomBytes(t, 4096)
			_, _, outsider := newKeyWallet(t)
			status, answer := storageAuthFetch(t, f, outsider, http.MethodPost, "/upload",
				map[string]any{"fileSize": len(data), "retentionPeriod": 43200})
			assertStorageIdentityRefused(t, status, answer)
			require.Zero(t, f.store.Status().Reserved)

			up, _, url := paidUpload(t, f, client, data)
			if rate > 0 {
				require.NotEmpty(t, capture.challenge().Get(headerBRC105Prefix))
			}
			renewed, err := up.RenewFile(t.Context(), url, 43200)
			require.NoError(t, err)
			require.Equal(t, "success", renewed.Status)

			price := quotedPrice(t, f, int64(len(data)), 43200)
			require.Equal(t, price, renewed.Amount)
			if rate > 0 {
				require.Equal(t, []uint64{uint64(price), uint64(price)}, f.wallet.internalized())
			} else {
				require.Empty(t, capture.challenge())
				require.Empty(t, f.wallet.internalized())
			}
			status, answer = renewAs(t, f, outsider, url, 43200)
			assertStorageIdentityRefused(t, status, answer)
		})
	}
}

func TestStorageAccessDiscoveryDoctorAndPrivacy(t *testing.T) {
	for _, mode := range []string{"open", "operator", "listed"} {
		t.Run(mode, func(t *testing.T) {
			f := newPaidStorageFixture(t, paidStorageRate)
			f.srv.authToken = "token"
			_, listed, _ := newKeyWallet(t)
			f.srv.SetStorageAccess(mode, []string{listed})
			f.srv.admin.cfg.Doctor = doctor.Inputs{Configured: true, ConfigLoaded: true}
			headerStore, err := headers.NewTestStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { headerStore.Close() })
			f.srv.headerStore = headerStore

			wantPriced := mode != "operator"
			discovery := discoveryEndpoints(t, f.srv)
			for _, path := range []string{"/upload", "/renew"} {
				entry, exists := discovery["POST "+path]
				require.Equal(t, wantPriced, exists, path)
				if wantPriced {
					require.Positive(t, entry.Price, path)
				}
			}
			require.Equal(t, wantPriced, f.srv.adminDoctorInputs().PaymentsConfigured)
			report := tokenAdminRequest(f.srv, http.MethodGet, "/admin/doctor", "token", "")
			require.Equal(t, http.StatusOK, report.Code)
			var body struct{ Results []doctor.Result }
			require.NoError(t, json.Unmarshal(report.Body.Bytes(), &body))
			checkStatus := doctor.StatusOK
			if !wantPriced {
				checkStatus = doctor.StatusSkipped
			}
			assertDoctorStatus(t, body.Results, "x402.discovery", checkStatus)
			assertDoctorStatus(t, body.Results, "payment_paths.discovery", checkStatus)
			require.Equal(t, mode, doctorResultByID(t, body.Results, "storage.draining").Fields["allow"])

			status := tokenAdminRequest(f.srv, http.MethodGet, "/admin/storage", "token", "")
			require.Equal(t, http.StatusOK, status.Code)
			if mode != "open" {
				require.Contains(t, status.Body.String(), `"allow":"`+mode+`"`)
			}
			for _, route := range []string{"/.well-known/anvil", "/.well-known/x402", "/status"} {
				public := storageRequest(t, f.srv, http.MethodGet, route, "", nil)
				require.Equal(t, http.StatusOK, public.Code, route)
				require.NotContains(t, public.Body.String(), "allowed_identities", route)
				require.NotContains(t, public.Body.String(), listed, route)
			}
			for path, body := range map[string]string{
				"/upload": `{"fileSize":4096,"retentionPeriod":43200}`,
				"/renew":  `{"uhrpUrl":"unused","additionalMinutes":43200}`,
			} {
				w := storageRequest(t, f.srv, http.MethodPost, path, body, map[string]string{"Content-Type": "application/json"})
				require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
				require.Equal(t, "ERR_BRC31_REQUIRED", codeOf(t, w))
				require.NotContains(t, w.Body.String(), listed)
			}
			require.Positive(t, quotedPrice(t, f, 4096, 43200))
		})
	}
}

func TestAdminStorageAccessSettingsReadBackAndApplyOnRestart(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Settings = store
	})
	read := func(mode string, ids []any) {
		t.Helper()
		response := tokenAdminRequest(srv, http.MethodGet, "/admin/settings", "test-token", "")
		require.Equal(t, http.StatusOK, response.Code)
		var entries []settings.Entry
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &entries))
		values := map[string]any{}
		for _, entry := range entries {
			if entry.Key == "storage.allow" || entry.Key == "storage.allowed_identities" {
				require.Equal(t, settings.AppliesRestart, entry.Applies)
				values[entry.Key] = entry.Value
			}
		}
		require.Equal(t, map[string]any{"storage.allow": mode, "storage.allowed_identities": ids}, values)
	}
	read("open", []any{})
	_, listed, _ := newKeyWallet(t)
	for _, mode := range []string{"operator", "listed", "open"} {
		body := `{"set":{"storage.allow":"` + mode + `","storage.allowed_identities":["` + listed + `"]}}`
		response := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "test-token", body)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		read(mode, []any{listed})
		require.Equal(t, "open", srv.storageAllowMode())
	}
}
