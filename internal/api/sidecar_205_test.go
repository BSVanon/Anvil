package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A worker's 205 carries no body to the client, over a real connection.
func TestSidecar205ReachesClientWithoutBody(t *testing.T) {
	handler, _, _, _ := sidecarFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusResetContent)
		_, _ = io.WriteString(w, "must not arrive")
	}, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	resp, err := server.Client().Get(server.URL + "/svc/x/a")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusResetContent, resp.StatusCode)
	require.Empty(t, strings.TrimSpace(string(body)))
	require.EqualValues(t, 0, resp.ContentLength)
}
