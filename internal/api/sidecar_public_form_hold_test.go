package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

// slowPieces is a body that sends pieces in order, pausing before each piece
// after the first, then the rest at once.
func slowPieces(pieces [][]byte, pause time.Duration, rest []byte) io.ReadCloser {
	r, w := io.Pipe()
	go func() {
		for i, piece := range pieces {
			if i > 0 {
				time.Sleep(pause)
			}
			if _, err := w.Write(piece); err != nil {
				return
			}
		}
		if _, err := w.Write(rest); err != nil {
			return
		}
		_ = w.Close()
	}()
	return r
}

// sendSlowSignedForm posts a native form carrying BRC-31 auth headers to an
// auth=none entry over a real connection (so read deadlines apply), its body
// arriving as slowPieces sends it.
func sendSlowSignedForm(t *testing.T, server *httptest.Server, form []byte, pieces [][]byte, pause time.Duration, rest []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/svc/x/a", slowPieces(pieces, pause, rest))
	require.NoError(t, err)
	req.ContentLength = int64(len(form))
	req.Header.Set("X-BSV-Auth-Version", "0.1")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

func publicSidecarForm(size int) []byte {
	head := "--b\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n"
	tail := "\r\n--b--\r\n"
	return []byte(head + strings.Repeat("x", size-len(head)-len(tail)) + tail)
}

// Fix 2, item 6 (R2): on an auth=none entry, a signed form's first 8 KiB are
// read only as the forward reads the body, under the entry's own deadline,
// so a client sending them in slow pieces over longer than the 15-second JSON
// read timeout, but within the entry's 30-second timeout, reaches the
// side-car byte for byte, as on 4851987d.
func TestPublicSidecarSlowFormHeadIsForwardedIntact(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.Auth, e.PriceSats, e.TimeoutSecs = "none", 0, 30 }, nil)
	server := httptest.NewServer(f.srv.Handler())
	t.Cleanup(server.Close)
	form := publicSidecarForm(12 << 10)
	var pieces [][]byte
	for i := 0; i < 8<<10; i += 2 << 10 {
		pieces = append(pieces, form[i:i+2<<10])
	}
	status, body := sendSlowSignedForm(t, server, form, pieces, 5500*time.Millisecond, form[8<<10:])
	require.Equal(t, http.StatusOK, status, body)
	calls := f.stub.recorded()
	require.Len(t, calls, 1)
	require.True(t, bytes.Equal(form, calls[0].body), "forwarded byte for byte")
}

// Fix 2, item 6 (R2): a body that stalls past the entry's own timeout gets
// the answer 4851987d gave, the forward's 504 ERR_SIDECAR_TIMEOUT, and
// nothing reaches the side-car.
func TestPublicSidecarStalledFormHeadAnswersAsTheForward(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.Auth, e.PriceSats, e.TimeoutSecs = "none", 0, 1 }, nil)
	server := httptest.NewServer(f.srv.Handler())
	t.Cleanup(server.Close)
	form := publicSidecarForm(4 << 10)
	status, body := sendSlowSignedForm(t, server, form, [][]byte{form[:512], form[512:1024]}, 2500*time.Millisecond, form[1024:])
	require.Equal(t, http.StatusGatewayTimeout, status, body)
	require.Contains(t, body, "ERR_SIDECAR_TIMEOUT")
	require.Empty(t, f.stub.recorded())
}
