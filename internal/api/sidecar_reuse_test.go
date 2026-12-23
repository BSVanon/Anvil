package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/stretchr/testify/require"
)

// Signed paid POSTs through the real side-car wrapper keep the client's
// HTTP/1.1 connection: the node's own request copy for the entry must not
// leave the outer request with a closed, unread body, which makes the server
// close the connection after the answer.
func TestSidecarSignedPaidForwardsReuseOneConnection(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(f.srv.Handler())
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	transport := &http.Transport{MaxIdleConnsPerHost: 4}
	t.Cleanup(transport.CloseIdleConnections)
	client := payingClient(t, brc105BuiltValid)
	fetch := authhttp.New(client, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())

	for range 2 {
		resp, err := fetch.Fetch(context.Background(), server.URL+"/svc/x/a", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"a":1}`),
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	require.Len(t, f.stub.recorded(), 2, "both paid forwards reached the side-car")
	require.EqualValues(t, 1, connections.Load(), "the signed paid forwards reused one client connection")
}
