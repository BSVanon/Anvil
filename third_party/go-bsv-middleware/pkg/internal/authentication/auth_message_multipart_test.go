package authentication

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMultipartRequestPayloadMatchesSDK411(t *testing.T) {
	var fixture struct {
		Method, Target, Body string
		Headers              map[string]string
		RequestID, Preimage  []byte
	}
	raw, err := os.ReadFile("testdata/multipart-request.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixture))

	req := httptest.NewRequest(fixture.Method, fixture.Target, strings.NewReader(fixture.Body))
	for name, value := range fixture.Headers {
		req.Header.Set(name, value)
	}
	payload, err := requestPayload(fixture.RequestID, req)
	require.NoError(t, err)
	require.Equal(t, fixture.Preimage, payload)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, fixture.Body, string(body))
	require.Equal(t, fixture.Headers["content-type"], req.Header.Get("Content-Type"))
}
