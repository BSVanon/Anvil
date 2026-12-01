package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc31GatedBody records the first attempt to read it and blocks that read
// until released.
type brc31GatedBody struct {
	attempted   chan struct{}
	release     chan struct{}
	attemptOnce sync.Once
	releaseOnce sync.Once
	body        *bytes.Reader
}

func newBRC31GatedBody(t *testing.T) *brc31GatedBody {
	b := &brc31GatedBody{attempted: make(chan struct{}), release: make(chan struct{}), body: bytes.NewReader([]byte(`{}`))}
	t.Cleanup(b.open)
	return b
}

func (b *brc31GatedBody) Read(p []byte) (int, error) {
	b.attemptOnce.Do(func() { close(b.attempted) })
	<-b.release
	return b.body.Read(p)
}

func (b *brc31GatedBody) Close() error { return nil }
func (b *brc31GatedBody) open()        { b.releaseOnce.Do(func() { close(b.release) }) }

func TestBRC31RemovedWaitGenerationIgnoresSameNonceReplacement(t *testing.T) {
	for _, test := range []struct {
		name    string
		replace func(*testing.T, *brc31SessionManager, *auth.PeerSession, *auth.PeerSession)
	}{
		{name: "remove then add", replace: func(t *testing.T, manager *brc31SessionManager, old, replacement *auth.PeerSession) {
			manager.RemoveSession(old)
			if err := manager.AddSession(replacement); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "add over the same nonce", replace: func(t *testing.T, manager *brc31SessionManager, _, replacement *auth.PeerSession) {
			if err := manager.AddSession(replacement); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientKey, err := ec.NewPrivateKey()
			if err != nil {
				t.Fatal(err)
			}
			_, _, nodeWallet := newKeyWallet(t)
			nonce, err := utils.CreateNonce(t.Context(), nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
			if err != nil {
				t.Fatal(err)
			}
			manager := newBRC31SessionManager(time.Hour, 10)
			t.Cleanup(manager.Close)
			old := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}
			if err := manager.AddSession(old); err != nil {
				t.Fatal(err)
			}
			srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: 5 * time.Second}
			handler := srv.boundBRC31Body(brc31TestMux("POST /listMessages"), brc31CertificateWaitMiddleware(t, nodeWallet, manager, 5*time.Second))
			request := brc31PendingRequest(t.Context(), clientKey.PubKey(), nonce, brc31LifecycleNonce(23))
			body := newBRC31GatedBody(t)
			request.Body = body
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				done <- response
			}()
			waitForBRC31WaitCount(t, srv.brc31Waits, 1)
			replacement := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}
			test.replace(t, manager, old, replacement)

			select {
			case response := <-done:
				if response.Code != http.StatusUnauthorized || response.Body.String() != `{"status":"error","code":"UNAUTHORIZED","message":"Session not found"}` {
					t.Fatalf("removed generation response = %d %q", response.Code, response.Body.String())
				}
				if got := response.Header().Get("Content-Type"); got != "application/json" {
					t.Fatalf("removed generation content type = %q", got)
				}
			case <-body.attempted:
				body.open()
				<-done
				t.Fatal("the waiter of a removed session read its body")
			case <-time.After(time.Second):
				replacement.IsAuthenticated = true
				manager.UpdateSession(replacement)
				body.open()
				<-done
				t.Fatal("the waiter of a removed session attached to the same-nonce replacement")
			}
			select {
			case <-body.attempted:
				t.Fatal("the waiter of a removed session read its body")
			default:
			}
			if got := srv.brc31Waits.inUse(); got != 0 {
				t.Fatalf("wait-pool places after removal = %d, want zero", got)
			}
		})
	}
}

// brc31ExpiryGoroutines counts the running session-manager timer loops.
func brc31ExpiryGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "(*brc31SessionManager).expirePendingSessions(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

func waitForBRC31ExpiryGoroutines(want int) int {
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := brc31ExpiryGoroutines()
		if got == want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBRC31ServerCloseStopsSessionManagerGoroutine(t *testing.T) {
	before := brc31ExpiryGoroutines()
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
	t.Cleanup(srv.Close)
	if got := waitForBRC31ExpiryGoroutines(before + 1); got != before+1 {
		t.Fatalf("session timer loops after NewServer = %d, want %d", got, before+1)
	}
	srv.Close()
	if got := waitForBRC31ExpiryGoroutines(before); got != before {
		t.Fatalf("session timer loops after Server.Close = %d, want %d", got, before)
	}
}
