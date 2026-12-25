package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every paid route has exactly one row, and only the storage routes,
// /broadcast and POST /data accept multipart payments in this step.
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
	require.ElementsMatch(t, []string{"POST /upload", "POST /renew", "POST /broadcast", "POST /data"}, multipart)
	for _, key := range []string{"POST /upload", "POST /renew"} {
		require.Equal(t, innerTypeLiteral, rows[key].innerType, "storage keeps its literal inner type")
		require.Equal(t, recoveryStorageV1, rows[key].recovery)
		require.Nil(t, rows[key].offerCheck, "storage validates in its own handler")
	}
	for _, key := range []string{"POST /broadcast", "POST /data"} {
		require.Equal(t, innerTypeAuthenticated, rows[key].innerType)
		require.Equal(t, recoveryMultipartV1, rows[key].recovery)
		require.NotNil(t, rows[key].offerCheck)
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
		{http.MethodGet, "/data", false}, {http.MethodPut, "/broadcast", false}, {http.MethodPost, "/relay/q", false},
		{http.MethodPost, "/q/example", false}, {http.MethodPost, "/svc/example/items", false}, {http.MethodPost, "/sendMessage", false},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		r.Header.Set("Content-Type", contentType)
		require.Equal(t, tc.want, brc105WireBoundary(r) == "table", "%s %s", tc.method, tc.target)
	}
}
