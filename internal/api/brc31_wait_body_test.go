package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type brc31SlowBody struct {
	remaining int64
	read      atomic.Int64
}

func (b *brc31SlowBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	if len(p) > 64<<10 {
		p = p[:64<<10]
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	for i := range p {
		p[i] = 'x'
	}
	time.Sleep(50 * time.Microsecond)
	b.remaining -= int64(len(p))
	b.read.Add(int64(len(p)))
	return len(p), nil
}

func (b *brc31SlowBody) Close() error { return nil }

type brc31BodyWaitResult struct {
	status int
	read   int64
}

func TestBRC31ParkedLargeBodiesHoldNoRouteGuardReservation(t *testing.T) {
	const bodySize = maxMessageboxJSONBody
	guard := routeguard.New(routeguard.MemoryBudget-routeguard.ExecAllowance, routeguard.CPUSlots, routeguard.JSONSlots, 3*time.Second)
	manager := newBRC31SessionManager(time.Hour, 1_000, 1_000)
	t.Cleanup(manager.Close)
	srv := &Server{
		brc31BodyGuard:   guard,
		brc31Sessions:    manager,
		brc31Waits:       newBRC31WaitAdmission(false, 1),
		brc31WaitTimeout: 10 * time.Second,
	}
	handler := srv.boundBRC31Body(brc31TestMux("POST /sendMessage", "POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Honest") == "true" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != bodySize {
			http.Error(w, fmt.Sprintf("read %d bytes: %v", n, err), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// The parked requests carry setUnsignedBRC31Headers' identity, so their
	// sessions store it, as sessions the SDK creates store the identity that
	// opened them.
	parkedIdentity, err := ec.PublicKeyFromString(unsignedBRC31IdentityKey)
	if err != nil {
		t.Fatal(err)
	}
	sessions := make([]*auth.PeerSession, 0, brc31CertificateWaitsGlobal)
	bodies := make([]brc31SlowBody, brc31CertificateWaitsGlobal)
	results := make(chan brc31BodyWaitResult, brc31CertificateWaitsGlobal)
	for i := range brc31CertificateWaitsGlobal {
		nonce := fmt.Sprintf("large-pending-%d", i)
		session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: parkedIdentity}
		if err := manager.AddSession(session); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
		bodies[i].remaining = bodySize
		request := httptest.NewRequest(http.MethodPost, "/listMessages", &bodies[i])
		request.ContentLength = bodySize
		request.RemoteAddr = fmt.Sprintf("198.51.%d.%d:1234", i/252+1, i%252+1)
		setUnsignedBRC31Headers(request)
		request.Header.Set(brc104.HeaderYourNonce, nonce)
		go func() {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			results <- brc31BodyWaitResult{status: response.Code, read: bodies[i].read.Load()}
		}()
	}
	waitForBRC31WaitCount(t, srv.brc31Waits, brc31CertificateWaitsGlobal)
	if got := guard.Reserved(); got != 0 {
		t.Fatalf("route guard reserved %d bytes for parked bodies, want zero", got)
	}
	for i := range bodies {
		if got := bodies[i].read.Load(); got != 0 {
			t.Fatalf("parked body %d read %d bytes before certificate approval", i, got)
		}
	}

	honestSession := &auth.PeerSession{SessionNonce: "honest", PeerIdentityKey: brc31WaitTestIdentity, IsAuthenticated: true}
	if err := manager.AddSession(honestSession); err != nil {
		t.Fatal(err)
	}
	honestRequest := brc31WaitTestRequest("/sendMessage", honestSession.SessionNonce, "203.0.113.1:1234")
	honestRequest.Header.Set("X-Test-Honest", "true")
	honest := runBRC31WaitRequest(handler, honestRequest)
	if honest.response.Code != http.StatusAccepted || honest.duration > 500*time.Millisecond {
		t.Fatalf("honest authenticated route = %d in %v, want normal 202 promptly; body %s", honest.response.Code, honest.duration, honest.response.Body.String())
	}

	for _, session := range sessions {
		session.IsAuthenticated = true
		manager.UpdateSession(session)
	}
	for range brc31CertificateWaitsGlobal {
		result := <-results
		if result.status != http.StatusNoContent || result.read != bodySize {
			t.Errorf("resumed body = status %d, bytes %d; want 204 and %d", result.status, result.read, bodySize)
		}
	}
	if got := guard.Reserved(); got != 0 {
		t.Fatalf("route guard retained %d bytes after all bodies completed", got)
	}
}
