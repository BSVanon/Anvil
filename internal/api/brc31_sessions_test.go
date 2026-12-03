package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func brc31TestCertificateRequest(t *testing.T) *utils.RequestedCertificateSet {
	t.Helper()
	typeID, err := wallet.CertificateTypeFromString("membership test")
	if err != nil {
		t.Fatal(err)
	}
	return &utils.RequestedCertificateSet{
		CertificateTypes: utils.RequestedCertificateTypeIDAndFieldList{typeID: {"role"}},
	}
}

func TestBRC31SessionManagerCapsFreshIdentityHandshakes(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 1_000)
	t.Cleanup(manager.Close)
	_, _, nodeWallet := newKeyWallet(t)
	handler := middleware.NewAuth(nodeWallet,
		middleware.WithAuthSessionManager(manager),
		middleware.WithAuthCertificatesToRequest(brc31TestCertificateRequest(t)),
	).HTTPHandler(http.NotFoundHandler())

	for i := 1; i <= 10_000; i++ {
		scalar := make([]byte, 32)
		binary.BigEndian.PutUint64(scalar[24:], uint64(i))
		_, identity := ec.PrivateKeyFromBytes(scalar)
		message := &auth.AuthMessage{
			Version:      auth.AUTH_VERSION,
			MessageType:  auth.MessageTypeInitialRequest,
			IdentityKey:  identity,
			InitialNonce: base64.StdEncoding.EncodeToString(scalar),
		}
		body, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/.well-known/auth", bytes.NewReader(body))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("handshake %d status = %d: %s", i, response.Code, response.Body.String())
		}
	}
	if sessions, pending := manager.sizes(); sessions > 1_000 || pending > 1_000 {
		t.Fatalf("manager sizes after 10,000 handshakes = sessions %d, pending %d; want both at most 1000", sessions, pending)
	}
}

func TestBRC31PendingSessionExpires(t *testing.T) {
	manager := newBRC31SessionManager(20*time.Millisecond, 10)
	t.Cleanup(manager.Close)
	session := &auth.PeerSession{SessionNonce: "expires"}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	changed, ok := manager.pendingSignal(session.SessionNonce)
	if !ok {
		t.Fatal("new pending session has no expiry signal")
	}
	select {
	case <-changed:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("pending session did not expire")
	}
	if manager.HasSession(session.SessionNonce) {
		t.Fatal("expired pending session remains in the SDK manager")
	}
	if sessions, pending := manager.sizes(); sessions != 0 || pending != 0 {
		t.Fatalf("sizes after expiry = sessions %d, pending %d; want zero", sessions, pending)
	}
}

func TestBRC31AuthenticatedSessionSurvivesPendingEviction(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 3, 3)
	t.Cleanup(manager.Close)
	authenticated := &auth.PeerSession{SessionNonce: "authenticated", IsAuthenticated: true, LastUpdate: 1}
	if err := manager.AddSession(authenticated); err != nil {
		t.Fatal(err)
	}
	for _, nonce := range []string{"pending-oldest", "pending-newer", "pending-trigger"} {
		if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce}); err != nil {
			t.Fatal(err)
		}
	}
	if !manager.HasSession(authenticated.SessionNonce) {
		t.Fatal("authenticated session was evicted while pending sessions existed")
	}
	if manager.HasSession("pending-oldest") {
		t.Fatal("oldest certificate-pending session was not evicted first")
	}
	if sessions, pending := manager.sizes(); sessions != 3 || pending != 2 {
		t.Fatalf("sizes = sessions %d, pending %d; want 3 and 2", sessions, pending)
	}
}

func TestBRC31SessionManagerDeletesPendingStateAndEvictsLRU(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 2, 2)
	t.Cleanup(manager.Close)
	pending := &auth.PeerSession{SessionNonce: "becomes-authenticated", LastUpdate: 1}
	if err := manager.AddSession(pending); err != nil {
		t.Fatal(err)
	}
	changed, ok := manager.pendingSignal(pending.SessionNonce)
	if !ok {
		t.Fatal("pending session has no change signal")
	}
	pending.IsAuthenticated = true
	manager.UpdateSession(pending)
	select {
	case <-changed:
	default:
		t.Fatal("authentication did not close the pending-session signal")
	}
	if sessions, waiting := manager.sizes(); sessions != 1 || waiting != 0 {
		t.Fatalf("sizes after authentication = sessions %d, pending %d; want 1 and 0", sessions, waiting)
	}

	newer := &auth.PeerSession{SessionNonce: "newer", IsAuthenticated: true, LastUpdate: 2}
	if err := manager.AddSession(newer); err != nil {
		t.Fatal(err)
	}
	newest := &auth.PeerSession{SessionNonce: "newest", IsAuthenticated: true, LastUpdate: 3}
	if err := manager.AddSession(newest); err != nil {
		t.Fatal(err)
	}
	if manager.HasSession(pending.SessionNonce) || !manager.HasSession(newer.SessionNonce) || !manager.HasSession(newest.SessionNonce) {
		t.Fatal("cap without pending sessions did not evict the least recently used session")
	}
}

func TestBRC31SessionManagerConcurrentLifecycleAndWaits(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 2_000)
	t.Cleanup(manager.Close)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range 500 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			nonce := fmt.Sprintf("race-%d", i)
			pending := &auth.PeerSession{SessionNonce: nonce, LastUpdate: int64(i)}
			_ = manager.AddSession(pending)
			changed, waiting := manager.pendingSignal(nonce)
			if i%2 == 0 {
				manager.UpdateSession(&auth.PeerSession{SessionNonce: nonce, IsAuthenticated: true, LastUpdate: int64(i + 1)})
			} else {
				manager.RemoveSession(pending)
			}
			if waiting {
				select {
				case <-changed:
				case <-time.After(time.Second):
					t.Errorf("session %s waiter was not signaled", nonce)
				}
			}
		}()
	}
	close(start)
	workers.Wait()
}

type brc31SessionRemovalCapture struct {
	inner  http.RoundTripper
	mu     sync.Mutex
	status int
	body   []byte
}

func (c *brc31SessionRemovalCapture) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := c.inner.RoundTrip(request)
	if response == nil || response.StatusCode < 400 || request.URL.Path != "/listMessages" {
		return response, err
	}
	raw, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		return nil, readErr
	}
	_ = response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(raw))
	c.mu.Lock()
	c.status = response.StatusCode
	c.body = append(c.body[:0], raw...)
	c.mu.Unlock()
	return response, err
}

func (c *brc31SessionRemovalCapture) result() (int, []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, append([]byte(nil), c.body...)
}

func TestBRC31AuthFetchAfterServerSessionRemoval(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	_, identity, clientWallet := newKeyWallet(t)
	pipeClient := newPipeHTTPClient(t, srv.Handler())
	capture := &brc31SessionRemovalCapture{inner: pipeClient.Transport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}))
	options := &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"},
		Body: []byte(`{"messageBox":"inbox"}`),
	}
	first, err := client.Fetch(context.Background(), "http://anvil.test/listMessages", options)
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	_ = first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", first.StatusCode)
	}
	session, err := srv.brc31Sessions.GetSession(identity)
	if err != nil {
		t.Fatal(err)
	}
	srv.brc31Sessions.RemoveSession(session)

	// go-sdk v1.7.10 re-handshakes once when the server drops the session, so
	// the second request succeeds on a fresh session. The server's own refusal
	// checked below proves the session really was gone.
	second, secondErr := client.Fetch(context.Background(), "http://anvil.test/listMessages", options)
	if secondErr != nil || second == nil {
		t.Fatalf("AuthFetch after server session removal did not recover: response %v, error %v", second, secondErr)
	}
	defer second.Body.Close()
	recovered, _ := io.ReadAll(second.Body)
	if second.StatusCode != http.StatusOK {
		t.Fatalf("AuthFetch after server session removal status = %d, want 200 after the re-handshake; body %s", second.StatusCode, recovered)
	}
	if _, err := srv.brc31Sessions.GetSession(identity); err != nil {
		t.Fatalf("server holds no session for the client after the re-handshake: %v", err)
	}
	status, raw := capture.result()
	var errorBody map[string]any
	if err := json.Unmarshal(raw, &errorBody); err != nil {
		t.Fatalf("underlying response body is not JSON: %v (%s)", err, raw)
	}
	if status != http.StatusUnauthorized || errorBody["code"] != "UNAUTHORIZED" {
		t.Fatalf("underlying response = %d %#v, want the server's 401 UNAUTHORIZED for the dropped session", status, errorBody)
	}
}
