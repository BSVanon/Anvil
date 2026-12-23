package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// fallbackPeer answers the BRC-31 handshake with 404, so the SDK falls back to
// its own bare client for the request itself, then serves the sync response with
// handler. That is the path a failed handshake takes in production.
func fallbackPeer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/auth", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	mux.HandleFunc("/member/requestSyncResponse", handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func fallbackClientRequest(t *testing.T, server *httptest.Server) (*http.Response, error) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	client := newBRC31HTTPClient(sdkwallet.NewTestWallet(t, key), slog.Default())
	request, err := http.NewRequest(http.MethodPost, server.URL+"/member/requestSyncResponse", nil)
	if err != nil {
		t.Fatal(err)
	}
	return client.Do(request)
}

// The plain request the BRC-31 client falls back to after a failed handshake is
// capped at netguard.MaxResponseBytes like every other reply, though the SDK
// sends it through a client of its own. The body is a stream of zeros that is
// never held in memory.
func TestMemberFallbackReplyIsCapped(t *testing.T) {
	const streamed = netguard.MaxResponseBytes + 4<<20
	server := fallbackPeer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, &memberZeroBody{left: streamed})
	})
	response, err := fallbackClientRequest(t, server)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read, err := io.Copy(io.Discard, response.Body)
	var tooLarge *http.MaxBytesError
	if !errors.As(err, &tooLarge) || tooLarge.Limit != netguard.MaxResponseBytes {
		t.Fatalf("read %d bytes of a %d-byte fallback reply, error %v; want MaxBytesError(%d)", read, int64(streamed), err, netguard.MaxResponseBytes)
	}
}

// The fallback exchange has a deadline too: a peer that sends headers and then
// stalls cannot hold the run, because the deadline rides on the request context
// the SDK's client honours.
func TestMemberFallbackExchangeHasDeadline(t *testing.T) {
	previous := memberGASPExchangeTimeout
	memberGASPExchangeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { memberGASPExchangeTimeout = previous })
	release := make(chan struct{})
	server := fallbackPeer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	// Registered after the server, so it runs first and frees the handler.
	t.Cleanup(func() { close(release) })
	done := make(chan error, 1)
	go func() {
		response, err := fallbackClientRequest(t, server)
		if err == nil {
			defer response.Body.Close()
			_, err = io.Copy(io.Discard, response.Body)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stalled fallback reply was read to its end")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled fallback reply was not cut by the exchange deadline")
	}
}
