package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// authFetchSenders counts goroutines parked sending a BRC-31 fetch result: the
// SDK sends it on an unbuffered channel and never receives again once the
// caller's context is done.
func authFetchSenders() int {
	var profile bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&profile, 2)
	count := 0
	for _, stack := range strings.Split(profile.String(), "\n\n") {
		if strings.Contains(stack, "chan send") && strings.Contains(stack, "authhttp.(*AuthFetch).Fetch") {
			count++
		}
	}
	return count
}

// A peer that stalls the handshake ends each exchange by the transport's own
// timeout, which the BRC-31 fetch receives. A request-context deadline at the
// same instant ends it by the context instead, and the fetch's goroutine is
// stranded: one per stalled exchange, for the life of the process.
func TestStalledHandshakesLeaveNoFetchGoroutines(t *testing.T) {
	previousTimeout, previousGrace := memberGASPExchangeTimeout, memberGASPDeadlineGrace
	memberGASPExchangeTimeout, memberGASPDeadlineGrace = 200*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { memberGASPExchangeTimeout, memberGASPDeadlineGrace = previousTimeout, previousGrace })
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/auth", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs before server.Close

	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	const calls = 4
	before := authFetchSenders()
	for i := 0; i < calls; i++ {
		client := newBRC31HTTPClient(sdkwallet.NewTestWallet(t, key), slog.Default())
		request, err := http.NewRequest(http.MethodPost, server.URL+"/member/requestSyncResponse", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}
	time.Sleep(time.Second) // let any stranded goroutine show
	if after := authFetchSenders(); after != before {
		t.Fatalf("%d fetch goroutines stranded after %d stalled handshakes (before: %d)", after-before, calls, before)
	}
}
