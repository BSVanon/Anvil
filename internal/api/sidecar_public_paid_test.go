package api

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

// An auth=none side-car with a price is a priced public route. The gate takes
// a payment there without a BRC-31 identity (BRC-121 here), so the route
// answers the same 402 as POST /broadcast at the same price, forwards a paid
// request with IdentityKey "unknown", the actual amount, Accepted and the txid, and
// refuses an underpayment and a replay without forwarding them. The operator
// token is served free.
func TestSidecarPublicPricedRouteTakesBRC121(t *testing.T) {
	fix := newBRC121Fix(t, 7)
	stub := newSidecarStub(t, nil)
	registry, secrets := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 7 })
	srv := testServer(t)
	srv.paymentGate = fix.pg
	srv.SetSidecars(registry)
	serve := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}

	broadcast, svc := serve("/broadcast", nil), serve("/svc/x/a", nil)
	require.Equal(t, http.StatusPaymentRequired, broadcast.Code)
	require.Equal(t, broadcast.Code, svc.Code)
	require.Equal(t, broadcast.Body.String(), svc.Body.String())
	for _, name := range []string{headerBRC121Sats, headerBRC121Server, "Content-Type", headerBRC105Sats, headerBRC105Prefix, headerChannelAccept} {
		require.Equal(t, broadcast.Header().Values(name), svc.Header().Values(name), name)
	}
	require.Equal(t, "7", svc.Header().Get(headerBRC121Sats))
	require.Empty(t, stub.recorded())

	payment := fix.payment(t, 8, brc121Pay{})
	paid := serve("/svc/x/a", payment)
	require.Equal(t, http.StatusOK, paid.Code, paid.Body.String())
	require.Equal(t, "served", paid.Body.String())
	raw, err := base64.StdEncoding.DecodeString(payment[headerBRC121Beef])
	require.NoError(t, err)
	parsed, err := parseBRC121BEEF(raw)
	require.NoError(t, err)
	calls := stub.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, sidecar.Caller{IdentityKey: "unknown", SatoshisPaid: 8, Accepted: true, Txid: parsed.Subject.String()},
		verifiedCaller(t, secrets, calls[0]))

	under := serve("/svc/x/b", fix.payment(t, 6, brc121Pay{}))
	require.Equal(t, http.StatusPaymentRequired, under.Code)
	replay := serve("/svc/x/a", payment)
	require.NotEqual(t, http.StatusOK, replay.Code)
	require.Len(t, stub.recorded(), 1, "an underpayment and a replay forward nothing")

	operator := serve("/svc/x/c", map[string]string{"Authorization": "Bearer test-token"})
	require.Equal(t, http.StatusOK, operator.Code)
	calls = stub.recorded()
	require.Len(t, calls, 2)
	require.Equal(t, sidecar.Caller{IdentityKey: "unknown"}, verifiedCaller(t, secrets, calls[1]))
	internalizes, _ := fix.wallet.recorded()
	require.Equal(t, 1, internalizes)
}
