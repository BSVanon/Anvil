package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

const brc31MassCertificateType = "membership test"

func brc31MassCertificateServer(t *testing.T) (*Server, *ec.PrivateKey) {
	t.Helper()
	certifier, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	typeID, err := wallet.CertificateTypeFromString(brc31MassCertificateType)
	if err != nil {
		t.Fatal(err)
	}
	typeBase64 := base64.StdEncoding.EncodeToString(typeID.Bytes())
	srv, _ := buildTestServerBRC31(t, func(nodeWallet wallet.Interface) CertificateAdmission {
		gate, err := certgate.New(certgate.Config{
			Certifiers:       []string{hex.EncodeToString(certifier.PubKey().Compressed())},
			Types:            []string{typeBase64},
			RevealFields:     map[string][]string{typeBase64: {"role"}},
			AllowUnrevocable: map[string]bool{typeBase64: true},
			RevocationCheck:  "strict",
			Recheck:          time.Hour,
			Wallet:           nodeWallet,
			Watcher:          apiCertWatcher{},
		})
		if err != nil {
			t.Fatal(err)
		}
		return CertificateAdmission{Gate: gate, RequireSender: true}
	})
	srv.brc31BodyGuard = routeguard.New(64<<20, 16, routeguard.JSONSlots, time.Second)
	return srv, certifier
}

type brc31ReadTrackingBody struct {
	io.ReadCloser
	read *atomic.Int64
}

func (b *brc31ReadTrackingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Add(int64(n))
	return n, err
}

func brc31MassCertificatePeer(t *testing.T, srv *Server, certifier *ec.PrivateKey, remote string, bodyRead *atomic.Int64) (*auth.Peer, wallet.Interface) {
	t.Helper()
	clientKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	baseWallet, err := wallet.NewCompletedProtoWallet(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	certificateWallet := wallet.NewTestWallet(t, clientKey)
	testcertificates.NewManager(t, certificateWallet).
		CertificateForTest().WithType(brc31MassCertificateType).
		WithFieldValue("role", "member").IssueWithCertifier(certifier)
	clientWallet := certificateClientWallet{Interface: baseWallet, certificates: certificateWallet}
	sourceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remote
		if bodyRead != nil && r.Header.Get(brc104.HeaderMessageType) == string(auth.MessageTypeGeneral) {
			r.Body = &brc31ReadTrackingBody{ReadCloser: r.Body, read: bodyRead}
		}
		srv.Handler().ServeHTTP(w, r)
	})
	transport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, sourceHandler))
	return auth.NewPeer(&auth.PeerOptions{Wallet: clientWallet, Transport: transport}), clientWallet
}

func TestBRC31CertificateWaitsDoNotHoldSharedRouteCapacity(t *testing.T) {
	const pendingClients = 64
	srv, certifier := brc31MassCertificateServer(t)
	// The signed requests may have an undeclared length, for which routeguard
	// reserves the route maximum. Leave room for every resumed list request and
	// its concurrent certificate-response handshake, so admission is independent
	// of how quickly the machine drains the resumed requests.
	srv.brc31BodyGuard = routeguard.New(
		int64(pendingClients)*(maxMessageboxJSONBody+maxBRC31HandshakeBody)*brc31BodyExpansion,
		16,
		routeguard.JSONSlots,
		30*time.Second, // queue patience: resumed requests may wait for a slot as long as the machine is slow
	)

	honestPeer, _ := brc31MassCertificatePeer(t, srv, certifier, "203.0.113.250:1234", nil)
	warm := fetchWithCertificatePeer(t, honestPeer, "/listMessages", `{"messageBox":"inbox"}`)
	_ = warm.Body.Close()
	if warm.StatusCode != http.StatusOK {
		t.Fatalf("honest warm-up status = %d, want 200", warm.StatusCode)
	}

	type certificateRequest struct {
		peer      *auth.Peer
		wallet    wallet.Interface
		server    *ec.PublicKey
		requested utils.RequestedCertificateSet
	}
	prepared := make(chan certificateRequest, pendingClients)
	type requestResult struct {
		response *http.Response
		err      error
	}
	results := make(chan requestResult, pendingClients)
	serverBodyReads := make([]atomic.Int64, pendingClients)
	padding := strings.Repeat("x", 32<<10)
	body := `{"messageBox":"inbox","padding":"` + padding + `"}`
	for i := range pendingClients {
		// Two identities per address: a client holds at most
		// routeguard.ClientReadPermits (8) reads at once, and four
		// identities with a resumed request and a certificate response each
		// sat exactly on that cap, so one extra in-flight request refused.
		remote := fmt.Sprintf("198.51.100.%d:1234", i/2+1)
		peer, clientWallet := brc31MassCertificatePeer(t, srv, certifier, remote, &serverBodyReads[i])
		peer.ListenForCertificatesRequested(func(_ context.Context, server *ec.PublicKey, requested utils.RequestedCertificateSet) error {
			prepared <- certificateRequest{peer: peer, wallet: clientWallet, server: server, requested: requested}
			return nil
		})
		go func() {
			response, err := requestWithCertificatePeer(t.Context(), peer, "/listMessages", body)
			results <- requestResult{response: response, err: err}
		}()
	}

	requests := make([]certificateRequest, 0, pendingClients)
	for range pendingClients {
		select {
		case request := <-prepared:
			requests = append(requests, request)
		case <-time.After(30 * time.Second):
			t.Fatal("not all fresh identities completed their initial handshake")
		}
	}
	waitForBRC31WaitCount(t, srv.brc31Waits, pendingClients)
	if got := srv.brc31BodyGuard.Reserved(); got != 0 {
		t.Fatalf("real certificate waits reserved %d route-guard bytes, want zero", got)
	}
	for i := range serverBodyReads {
		if got := serverBodyReads[i].Load(); got != 0 {
			t.Fatalf("real pending client %d had %d body bytes read before certificate approval", i, got)
		}
	}

	started := time.Now()
	honest := fetchWithCertificatePeer(t, honestPeer, "/messages/session", `{}`)
	honestDuration := time.Since(started)
	defer honest.Body.Close()
	if honest.StatusCode != http.StatusOK || honestDuration > 5*time.Second {
		raw, _ := io.ReadAll(honest.Body)
		t.Fatalf("honest authenticated route = %d in %v, want normal 200 promptly; body %s", honest.StatusCode, honestDuration, raw)
	}

	// The waiting clients are released in batches. Each resumed request and
	// each certificate response takes a JSON slot at once, without waiting,
	// and there are routeguard.JSONSlots of them: releasing all 64 together
	// refused (503) whichever came last whenever the machine drained the
	// resumed requests slowly. A batch of 16 needs at most 32 slots.
	const releaseBatch = 16
	for from := 0; from < len(requests); from += releaseBatch {
		batch := requests[from:min(from+releaseBatch, len(requests))]
		certificatesDone := make(chan error, len(batch))
		for _, request := range batch {
			go func() {
				certs, err := utils.GetVerifiableCertificates(t.Context(), &utils.GetVerifiableCertificatesOptions{
					Wallet: request.wallet, RequestedCertificates: &request.requested, VerifierIdentityKey: request.server,
				})
				if err == nil {
					err = request.peer.SendCertificateResponse(t.Context(), request.server, certs)
				}
				certificatesDone <- err
			}()
		}
		for range batch {
			if err := <-certificatesDone; err != nil {
				t.Fatalf("send certificate response: %v", err)
			}
		}
		for range batch {
			select {
			case result := <-results:
				if result.err != nil {
					t.Errorf("resumed real request: %v", result.err)
					continue
				}
				if result.response.StatusCode != http.StatusOK {
					raw, _ := io.ReadAll(result.response.Body)
					t.Errorf("resumed real request status = %d: %s", result.response.StatusCode, raw)
				}
				_ = result.response.Body.Close()
			case <-time.After(60 * time.Second):
				t.Fatal("not all certificate-approved requests completed")
			}
		}
	}
}
