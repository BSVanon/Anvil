package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const memberAuthTestBodyBytes = 4 * 1024 * 1024

type memberAuthRoundTripper func(*http.Request) (*http.Response, error)

func (fn memberAuthRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

type memberAuthCountingBody struct {
	reader io.Reader
	read   atomic.Int64
}

func (b *memberAuthCountingBody) Read(data []byte) (int, error) {
	n, err := b.reader.Read(data)
	b.read.Add(int64(n))
	return n, err
}

func (b *memberAuthCountingBody) Close() error { return nil }

func TestMemberBRC31AuthResponseBodiesAreCapped(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		limit  int64
	}{
		{name: "error", status: http.StatusUnauthorized, limit: memberBRC31AuthErrorResponseBytes},
		{name: "success", status: http.StatusOK, limit: memberBRC31AuthResponseBytes},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &memberAuthCountingBody{reader: strings.NewReader(strings.Repeat("x", memberAuthTestBodyBytes))}
			client := &http.Client{Transport: memberGASPResponseCapTransport{base: memberAuthRoundTripper(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: test.status, Header: make(http.Header), Request: request, Body: body}, nil
			})}}
			request, err := http.NewRequest(http.MethodPost, "http://member.invalid/.well-known/auth", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			_, err = io.ReadAll(response.Body)
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) || tooLarge.Limit != test.limit {
				t.Fatalf("read error = %v, want MaxBytesError(%d)", err, test.limit)
			}
			if got, maximum := body.read.Load(), test.limit+1024; got > maximum {
				t.Fatalf("handshake body read = %d, want at most %d", got, maximum)
			}
		})
	}
}

func TestMemberAuthErrorBodyIsCappedAndFallsBack(t *testing.T) {
	var handshake, fallback atomic.Int64
	source, _ := newMemberSyncEngine(t, false)
	tagged, outpoint := memberSyncTaggedBEEF(t)
	if _, err := source.Submit(provenance.WithIngress(t.Context(), provenance.IngressPublic), tagged, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	handlers := v3engine.NewHandlers(source)
	legacy := http.NewServeMux()
	legacy.HandleFunc("/.well-known/auth", func(writer http.ResponseWriter, _ *http.Request) {
		handshake.Add(1)
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(writer, strings.Repeat("x", memberAuthTestBodyBytes))
	})
	// A v3.8.0-shaped member has no /member route: every method answers 404,
	// so the OPTIONS probe sees the route as absent. Count the plain POST the
	// SDK sends after the refused handshake.
	legacy.HandleFunc("/member/requestSyncResponse", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			fallback.Add(1)
		}
		writer.WriteHeader(http.StatusNotFound)
	})
	legacy.HandleFunc("POST /requestSyncResponse", handlers.RequestSyncResponse)
	legacy.HandleFunc("POST /requestForeignGASPNode", handlers.RequestForeignGASPNode)
	server := httptest.NewServer(legacy)
	t.Cleanup(server.Close)

	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	client := newBRC31HTTPClient(sdkwallet.NewTestWallet(t, key), slog.Default())
	target, targetStore := newMemberSyncEngine(t, true)
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, server.URL, 1, client, http.DefaultClient, slog.Default(), nil); err != nil {
		t.Fatalf("fallback sync: %v", err)
	}
	if handshake.Load() != 1 || fallback.Load() != 1 {
		t.Fatalf("handshake=%d fallback=%d; want 1, 1", handshake.Load(), fallback.Load())
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(t.Context(), outpoint, &topic, nil, false); err != nil {
		t.Fatalf("public output not synced through fallback: %v", err)
	}
}
