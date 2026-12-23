package api

import (
	"context"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func certificateRequestOf(s *Server) *utils.RequestedCertificateSet {
	cfg := &middleware.AuthMiddlewareConfig{}
	for _, option := range s.certificateAuthOptions() {
		option(cfg)
	}
	return cfg.CertificatesToRequest
}

// handshakeRequest starts one BRC-31 request and reports the certificate set
// the server's handshake asked this client for (nil when it asked for none),
// and the request's answer when it completed without one.
func handshakeRequest(t *testing.T, h *certPaidHarness, path string) (*utils.RequestedCertificateSet, *http.Response) {
	t.Helper()
	client := newPipeHTTPClient(t, h.srv.Handler())
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: h.clientWallet, Transport: newCertificateHTTPTransport(t, client)})
	requested := make(chan utils.RequestedCertificateSet, 1)
	peer.ListenForCertificatesRequested(func(_ context.Context, _ *ec.PublicKey, set utils.RequestedCertificateSet) error {
		requested <- set
		return nil
	})
	type result struct {
		response *http.Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := peerGet(t.Context(), peer, path, 77)
		done <- result{response, err}
	}()
	select {
	case set := <-requested:
		return &set, nil
	case got := <-done:
		if got.err != nil {
			t.Fatalf("request without a certificate request failed: %v", got.err)
		}
		t.Cleanup(func() { _ = got.response.Body.Close() })
		return nil, got.response
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake neither asked for certificates nor answered")
	}
	return nil, nil
}

// Rule 2: a node whose certgate guards nothing but paid routes asks every
// BRC-31 client for its set during the handshake.
func TestCertificatePaidPathsRequestCertificatesInHandshake(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, revocable: true})
	want := h.gate.RequestedCertificates()
	set := certificateRequestOf(h.srv)
	if set == nil || len(set.Certifiers) != 1 || len(set.CertificateTypes) != 1 {
		t.Fatalf("handshake options do not request the set: %+v", set)
	}
	requested, _ := handshakeRequest(t, h, "/headers/tip")
	if requested == nil {
		t.Fatal("the handshake did not ask the client for certificates")
	}
	if len(requested.Certifiers) != 1 || hex.EncodeToString(requested.Certifiers[0].Compressed()) != hex.EncodeToString(want.Certifiers[0].Compressed()) {
		t.Fatalf("requested certifiers = %v", requested.Certifiers)
	}
	for typ, fields := range want.CertificateTypes {
		if got := requested.CertificateTypes[typ]; len(got) != len(fields) || got[0] != "role" {
			t.Fatalf("requested fields for %v = %v", typ, got)
		}
	}
}

func TestCertificatePaidPathsEmptyRequestsNothing(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{sendCerts: true, revocable: true})
	if set := certificateRequestOf(h.srv); set != nil {
		t.Fatalf("handshake options request a set with no use: %+v", set)
	}
	requested, got := handshakeRequest(t, h, "/headers/tip")
	if requested != nil {
		t.Fatalf("the handshake asked for certificates with paths empty: %+v", requested)
	}
	if got == nil || got.StatusCode != http.StatusOK {
		t.Fatalf("ungated route = %+v", got)
	}
	if h.srv.paymentCertificates != nil || h.srv.paymentGate.certificates != nil {
		t.Fatal("an empty path list installed a certificate policy")
	}
}
