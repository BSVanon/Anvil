package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// The harness's api.brc31_certificate_wait for these tests, and the slack
// allowed around it: well under the wait, so "no wait" and "waited it out"
// cannot be confused.
const (
	ungatedWait  = 900 * time.Millisecond
	ungatedSlack = 300 * time.Millisecond
)

type ungatedAnswer struct {
	status  int
	body    string
	elapsed time.Duration
}

// generalWire records each non-handshake HTTP answer on the wire, as sent,
// with the time the node took to answer it: a middleware refusal such as
// 408 is not a signed BRC-104 response, and a client's own pauses between
// requests (AuthFetch waits after answering a certificate request) are not
// the node's.
type generalWire struct {
	base    http.RoundTripper
	mu      sync.Mutex
	answers []ungatedAnswer
	first   chan struct{}
}

func newGeneralWire(base http.RoundTripper) *generalWire {
	return &generalWire{base: base, first: make(chan struct{})}
}

func (g *generalWire) RoundTrip(r *http.Request) (*http.Response, error) {
	started := time.Now()
	resp, err := g.base.RoundTrip(r)
	if err != nil || r.URL.Path == "/.well-known/auth" {
		return resp, err
	}
	body, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(started)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	g.mu.Lock()
	g.answers = append(g.answers, ungatedAnswer{status: resp.StatusCode, body: string(body), elapsed: elapsed})
	if len(g.answers) == 1 {
		close(g.first)
	}
	g.mu.Unlock()
	return resp, err
}

func (g *generalWire) last() ungatedAnswer {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.answers[len(g.answers)-1]
}

// certlessGet is one BRC-31 GET from a client with no certificate. When the
// node's handshake asks for certificates, the client either never answers
// the request or answers it with no certificates.
func certlessGet(t *testing.T, h *certPaidHarness, path string, answerEmpty bool) ungatedAnswer {
	t.Helper()
	client := newPipeHTTPClient(t, h.srv.Handler())
	wire := newGeneralWire(client.Transport)
	client.Transport = wire
	_, _, certless := newKeyWallet(t)
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: certless, Transport: newCertificateHTTPTransport(t, client)})
	peer.ListenForCertificatesRequested(func(ctx context.Context, verifier *ec.PublicKey, _ utils.RequestedCertificateSet) error {
		if answerEmpty {
			return peer.SendCertificateResponse(ctx, verifier, []*certificates.VerifiableCertificate{})
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() { _, _ = peerGet(ctx, peer, path, 1) }()
	select {
	case <-wire.first:
	case <-ctx.Done():
		t.Fatalf("no answer on the wire for %s", path)
	}
	return wire.last()
}

// admittedGet is one BRC-31 GET from h's client, which holds the
// certificate, timed on the wire.
func admittedGet(t *testing.T, h *certPaidHarness, client *authhttp.AuthFetch, wire *generalWire, path string) ungatedAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resp, err := client.Fetch(ctx, h.ts.URL+path, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("admitted BRC-31 %s: %v", path, err)
	}
	resp.Body.Close()
	return wire.last()
}

func requireWithin(t *testing.T, what string, got, low, high time.Duration) {
	t.Helper()
	if got < low || got > high {
		t.Fatalf("%s took %v, want %v to %v", what, got, low, high)
	}
}

// A1 (amended plan D8 rule 4): with paths set, every BRC-31 route on the node
// needs the certificate set requested at the handshake, ungated routes
// included. Plain HTTP routes and admitted BRC-31 clients see the node as a
// node with paths empty does; a BRC-31 client without a certificate waits
// out api.brc31_certificate_wait and gets 408 CERTIFICATE_TIMEOUT.
func TestCertificatePaidPathsMakeBRC31CertificateOnly(t *testing.T) {
	newNode := func(paths []string, sendCerts bool) *certPaidHarness {
		return newCertPaidHarness(t, certPaidOptions{paths: paths, sendCerts: sendCerts, revocable: true, certificateWait: ungatedWait})
	}
	empty, gated := newNode(nil, true), newNode([]string{"/status"}, true)

	t.Run("plain HTTP routes are unchanged", func(t *testing.T) {
		for _, path := range []string{"/headers/tip", "/tx/" + strings.Repeat("a", 64) + "/status", "/getPresentHeight"} {
			started := time.Now()
			want := empty.plain(t, path)
			wantElapsed := time.Since(started)
			started = time.Now()
			got := gated.plain(t, path)
			gotElapsed := time.Since(started)
			if want.status != got.status || want.body != got.body || want.header.Get("Content-Type") != got.header.Get("Content-Type") {
				t.Errorf("plain %s: paths set %d %q, paths empty %d %q", path, got.status, got.body, want.status, want.body)
			}
			requireWithin(t, "plain "+path+" on the paths-set node", gotElapsed, 0, wantElapsed+ungatedSlack)
		}
	})

	t.Run("an admitted BRC-31 client is served without a wait", func(t *testing.T) {
		emptyWire, gatedWire := newGeneralWire(http.DefaultTransport), newGeneralWire(http.DefaultTransport)
		emptyClient := authhttp.New(empty.clientWallet, authhttp.WithHttpClient(&http.Client{Transport: emptyWire}), authhttp.WithoutLogging())
		gatedClient := authhttp.New(gated.clientWallet, authhttp.WithHttpClient(&http.Client{Transport: gatedWire}), authhttp.WithoutLogging())
		for _, path := range []string{"/headers/tip", "/stats", "/headers/tip"} {
			want, got := admittedGet(t, empty, emptyClient, emptyWire, path), admittedGet(t, gated, gatedClient, gatedWire, path)
			if got.status != http.StatusOK || got.status != want.status || (path == "/headers/tip" && got.body != want.body) {
				t.Fatalf("admitted BRC-31 %s: paths set %d %s, paths empty %d %s", path, got.status, got.body, want.status, want.body)
			}
			requireWithin(t, "admitted BRC-31 "+path+" on the paths-set node", got.elapsed, 0, ungatedSlack)
		}
		if !gated.gate.Admitted(t.Context(), gated.identity) {
			t.Fatal("the client's certificate was not admitted at the handshake")
		}
	})

	t.Run("a BRC-31 client without a certificate gets CERTIFICATE_TIMEOUT", func(t *testing.T) {
		for _, answerEmpty := range []bool{false, true} {
			name := map[bool]string{false: "never answers", true: "answers with no certificates"}[answerEmpty]
			if open := certlessGet(t, empty, "/headers/tip", answerEmpty); open.status != http.StatusOK {
				t.Fatalf("%s, paths empty: %+v", name, open)
			} else {
				requireWithin(t, name+" on the paths-empty node", open.elapsed, 0, ungatedSlack)
			}
			got := certlessGet(t, gated, "/headers/tip", answerEmpty)
			var body struct{ Code string }
			_ = json.Unmarshal([]byte(got.body), &body)
			if got.status != http.StatusRequestTimeout || body.Code != "CERTIFICATE_TIMEOUT" {
				t.Fatalf("%s, paths set: %d %s, want 408 CERTIFICATE_TIMEOUT", name, got.status, got.body)
			}
			requireWithin(t, name+" on the paths-set node", got.elapsed, ungatedWait, ungatedWait+ungatedSlack)
		}
	})
}
