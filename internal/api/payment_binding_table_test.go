package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

// Every paid route has exactly one row, and every paid route with a body
// (storage, /broadcast, POST /data, /relay/q, /q/{id} and both side-car
// kinds) accepts multipart payments; the paid GET reads stay header-only.
func TestPaymentBindingTableCoversEveryPaidRoute(t *testing.T) {
	rows := map[string]paymentBindingRow{}
	for _, row := range paymentBindingTable {
		key := row.Method + " " + row.Pattern
		_, duplicate := rows[key]
		require.False(t, duplicate, key)
		require.NotEmpty(t, row.Bound, key)
		require.NotEmpty(t, row.Unbound, key)
		require.NotEmpty(t, row.Replay, key)
		rows[key] = row
	}
	f := newPaidStorageFixture(t, paidStorageRate)
	require.NotEmpty(t, f.srv.paidRoutePatterns)
	for _, pattern := range f.srv.paidRoutePatterns {
		_, ok := rows[pattern]
		require.True(t, ok, "mounted paid route %s has no binding row", pattern)
	}
	paidEndpointsMu.Lock()
	catalog := append([]PaidEndpoint(nil), paidEndpoints...)
	paidEndpointsMu.Unlock()
	for _, endpoint := range catalog {
		if endpoint.free || strings.HasPrefix(endpoint.Path, "/content/") {
			continue
		}
		_, ok := rows[endpoint.Method+" "+endpoint.Path]
		require.True(t, ok, "catalog route %s %s has no binding row", endpoint.Method, endpoint.Path)
	}
	for _, key := range []string{"POST /q/{id}", "* /svc/{name}/... fixed price", "* /svc/{name}/... pricing=sidecar",
		"GET /content/{origin}", "GET /content/{origin}/{path...}"} {
		_, ok := rows[key]
		require.True(t, ok, key)
	}

	var multipart []string
	for key, row := range rows {
		if row.Multipart {
			multipart = append(multipart, key)
		}
	}
	require.ElementsMatch(t, []string{"POST /upload", "POST /renew", "POST /broadcast", "POST /data", "POST /relay/q",
		"POST /q/{id}", "* /svc/{name}/... fixed price", "* /svc/{name}/... pricing=sidecar"}, multipart)
	for _, key := range []string{"POST /upload", "POST /renew"} {
		require.Equal(t, innerTypeLiteral, rows[key].innerType, "storage keeps its literal inner type")
		require.Equal(t, recoveryStorageV1, rows[key].recovery)
		require.Nil(t, rows[key].offerCheck, "storage validates in its own handler")
	}
	for _, key := range []string{"POST /broadcast", "POST /data", "POST /q/{id}"} {
		require.Equal(t, innerTypeAuthenticated, rows[key].innerType)
		require.Equal(t, recoveryMultipartV1, rows[key].recovery)
		require.NotNil(t, rows[key].offerCheck)
	}
	// The relay validates its whole request before any offer (readRelayRequest).
	require.Equal(t, innerTypeAuthenticated, rows["POST /relay/q"].innerType)
	require.Equal(t, recoveryMultipartV1, rows["POST /relay/q"].recovery)
	require.Nil(t, rows["POST /relay/q"].offerCheck)
	for _, key := range []string{"* /svc/{name}/... fixed price", "* /svc/{name}/... pricing=sidecar"} {
		require.Equal(t, innerTypeNeutral, rows[key].innerType, "a side-car is forwarded the type")
		require.Equal(t, recoveryMultipartV1, rows[key].recovery)
		require.NotNil(t, rows[key].keepsShape)
	}
	require.True(t, rows["POST /broadcast"].parsesBEEF)
	for key, row := range rows {
		require.Equal(t, key == "POST /broadcast", row.parsesBEEF, key)
	}
}

// The request path reads the table: recognition follows the row, by method
// and path alone.
func TestPaymentBindingTableDrivesRecognition(t *testing.T) {
	const contentType = "multipart/form-data; boundary=table"
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodPost, "/upload", true}, {http.MethodPost, "/renew", true},
		{http.MethodPost, "/broadcast", true}, {http.MethodPost, "/broadcast?arc=true", true}, {http.MethodPost, "/data", true},
		{http.MethodGet, "/data", false}, {http.MethodPut, "/broadcast", false}, {http.MethodPost, "/relay/q", true},
		{http.MethodPost, "/q/" + sdk411QueueID, true}, {http.MethodPost, "/q/a%2Fb", true}, {http.MethodPost, "/q/x/quote", false},
		{http.MethodPost, "/q/", false}, {http.MethodGet, "/q/" + sdk411QueueID, false},
		{http.MethodPost, "/svc/example/items", false}, {http.MethodPost, "/sendMessage", false},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		r.Header.Set("Content-Type", contentType)
		require.Equal(t, tc.want, brc105WireBoundary(r) == "table", "%s %s", tc.method, tc.target)
	}
	// A side-car request is recognized by its matched entry, whatever its
	// price, pricing kind or method.
	for _, configure := range []func(*sidecar.Entry){
		func(*sidecar.Entry) {}, func(e *sidecar.Entry) { e.PriceSats = 0 },
		func(e *sidecar.Entry) { e.Pricing, e.MaxPriceSats = sidecar.PricingSidecar, 100 },
	} {
		entry := sidecar.DefaultEntry("x", "http://127.0.0.1:1")
		configure(&entry)
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			r := withSidecarEntry(httptest.NewRequest(method, "/svc/x/a", nil), entry)
			r.Header.Set("Content-Type", contentType)
			require.Equal(t, "table", brc105WireBoundary(r), method)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := withSidecarEntry(httptest.NewRequest(method, "/svc/x/a", nil), entry)
			r.Header.Set("Content-Type", contentType)
			require.Empty(t, brc105WireBoundary(r), method)
		}
	}
}
