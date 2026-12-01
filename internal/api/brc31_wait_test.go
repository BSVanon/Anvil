package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var brc31WaitTestIdentity = func() *ec.PublicKey {
	key, err := ec.NewPrivateKey()
	if err != nil {
		panic(err)
	}
	return key.PubKey()
}()

type brc31WaitResult struct {
	response *httptest.ResponseRecorder
	duration time.Duration
}

func newBRC31WaitTestHandler(t *testing.T, next http.Handler) (*Server, http.Handler) {
	t.Helper()
	sessions := newBRC31SessionManager(time.Hour, defaultBRC31MaxSessions)
	t.Cleanup(sessions.Close)
	s := &Server{
		brc31BodyGuard:   routeguard.New(32<<20, 1, routeguard.JSONSlots, 20*time.Millisecond),
		brc31Sessions:    sessions,
		brc31Waits:       newBRC31WaitAdmission(false, 1),
		brc31WaitTimeout: 5 * time.Second,
	}
	mux := brc31TestMux("POST /sendMessage", "POST /listMessages")
	return s, s.boundBRC31Body(mux, next)
}

func addBRC31WaitTestSession(t *testing.T, sessions *brc31SessionManager, nonce string, authenticated bool) {
	t.Helper()
	if err := sessions.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: brc31WaitTestIdentity, IsAuthenticated: authenticated}); err != nil {
		t.Fatal(err)
	}
}

func brc31WaitTestRequest(path, nonce, remote string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
	req.RemoteAddr = remote
	req.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
	req.Header.Set(brc104.HeaderIdentityKey, brc31WaitTestIdentity.ToDERHex())
	req.Header.Set(brc104.HeaderYourNonce, nonce)
	return req
}

func runBRC31WaitRequest(handler http.Handler, request *http.Request) brc31WaitResult {
	response := httptest.NewRecorder()
	started := time.Now()
	handler.ServeHTTP(response, request)
	return brc31WaitResult{response: response, duration: time.Since(started)}
}

func assertAuthCapacity(t *testing.T, result brc31WaitResult) {
	t.Helper()
	if result.response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", result.response.Code, result.response.Body.String())
	}
	if result.duration > 500*time.Millisecond {
		t.Fatalf("capacity refusal took %v, want an immediate answer", result.duration)
	}
	var body map[string]any
	if err := json.Unmarshal(result.response.Body.Bytes(), &body); err != nil {
		t.Fatalf("capacity body is not JSON: %v", err)
	}
	if body["status"] != "error" || body["code"] != "ERR_AUTH_CAPACITY" || body["description"] != "Authentication is temporarily at capacity" {
		t.Fatalf("capacity body = %#v", body)
	}
}

func waitForBRC31WaitCount(t *testing.T, waits *brc31WaitAdmission, count int) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		waits.waitUntilInUse(count)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("only some of %d certificate-pending requests entered the wait pool", count)
	}
}

func TestBRC31CertificateWaitPerClientCap(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv, handler := newBRC31WaitTestHandler(t, next)
	results := make(chan brc31WaitResult, 5)
	sessions := make([]*auth.PeerSession, 0, brc31CertificateWaitsPerClient)
	const remote = "198.51.100.77:1234"
	for i := range brc31CertificateWaitsPerClient {
		nonce := fmt.Sprintf("same-client-%d", i)
		session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: brc31WaitTestIdentity}
		if err := srv.brc31Sessions.AddSession(session); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
		go func() { results <- runBRC31WaitRequest(handler, brc31WaitTestRequest("/sendMessage", nonce, remote)) }()
	}
	waitForBRC31WaitCount(t, srv.brc31Waits, brc31CertificateWaitsPerClient)

	addBRC31WaitTestSession(t, srv.brc31Sessions, "same-client-over", false)
	fifthDone := make(chan brc31WaitResult, 1)
	go func() {
		fifthDone <- runBRC31WaitRequest(handler, brc31WaitTestRequest("/sendMessage", "same-client-over", remote))
	}()
	var fifth brc31WaitResult
	select {
	case fifth = <-fifthDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("fifth certificate wait did not receive an immediate capacity refusal")
	}
	assertAuthCapacity(t, fifth)

	for _, session := range sessions {
		session.IsAuthenticated = true
		srv.brc31Sessions.UpdateSession(session)
	}
	for range brc31CertificateWaitsPerClient {
		<-results
	}
}

func TestBRC31CertificateWaitGlobalCap(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv, handler := newBRC31WaitTestHandler(t, next)
	sessions := make([]*auth.PeerSession, 0, brc31CertificateWaitsGlobal)

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(brc31CertificateWaitsGlobal)
	for i := range brc31CertificateWaitsGlobal {
		nonce := fmt.Sprintf("global-%d", i)
		session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: brc31WaitTestIdentity}
		if err := srv.brc31Sessions.AddSession(session); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
		remote := fmt.Sprintf("198.51.%d.%d:1234", i/254, i%254+1)
		go func() {
			defer wg.Done()
			runBRC31WaitRequest(handler, brc31WaitTestRequest("/sendMessage", nonce, remote))
		}()
	}
	waitForBRC31WaitCount(t, srv.brc31Waits, brc31CertificateWaitsGlobal)
	if got := srv.brc31Waits.inUse(); got != brc31CertificateWaitsGlobal {
		t.Fatalf("dedicated waits = %d, want %d", got, brc31CertificateWaitsGlobal)
	}

	addBRC31WaitTestSession(t, srv.brc31Sessions, "global-over", false)
	over := runBRC31WaitRequest(handler, brc31WaitTestRequest("/sendMessage", "global-over", "203.0.113.254:1234"))
	assertAuthCapacity(t, over)

	for _, session := range sessions {
		session.IsAuthenticated = true
		srv.brc31Sessions.UpdateSession(session)
	}
	wg.Wait()
}
