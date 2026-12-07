package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// recordedGeneral keeps the status and body of every general-message answer
// the server wrote, so a test sees what a refused message was answered with.
type recordedGeneral struct {
	mu      sync.Mutex
	answers []string
}

func (r *recordedGeneral) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-BSV-Auth-Message-Type") != "general" {
			next.ServeHTTP(w, req)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, req)
		r.mu.Lock()
		r.answers = append(r.answers, strings.TrimSpace(http.StatusText(rec.Code))+" "+rec.Body.String())
		r.mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func (r *recordedGeneral) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.answers) == 0 {
		return ""
	}
	return r.answers[len(r.answers)-1]
}

// TestBRC31GeneralMessageSignedByAnotherIdentityOnASessionIsRefused is the
// end-to-end check of go-sdk v1.7.11's session-peer rule (and of Anvil's own
// gate in front of it) through the real server: identity A opens a session
// and gets a 200; identity B then signs a general message that names A's
// session. The server must refuse it with the fixed BRC-31 failure shape,
// neither a 200 nor a 500 and never the SDK's error text, and A's session
// must still work afterwards.
func TestBRC31GeneralMessageSignedByAnotherIdentityOnASessionIsRefused(t *testing.T) {
	srv, nodeHex := buildTestServerBRC31(t, nil)
	serverKey, err := ec.PublicKeyFromString(nodeHex)
	if err != nil {
		t.Fatal(err)
	}
	var recorded recordedGeneral
	client := newPipeHTTPClient(t, recorded.wrap(srv.Handler()))

	_, _, walletA := newKeyWallet(t)
	sessionsA := auth.NewSessionManager()
	peerA := auth.NewPeer(&auth.PeerOptions{Wallet: walletA, Transport: newCertificateHTTPTransport(t, client), SessionManager: sessionsA})
	first := fetchWithCertificatePeer(t, peerA, "/listMessages", `{"messageBox":"inbox"}`)
	_ = first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("identity A's own request = %d, want 200", first.StatusCode)
	}
	sessionA, err := sessionsA.GetSession(serverKey.ToDERHex())
	if err != nil || sessionA == nil || sessionA.PeerNonce == "" {
		t.Fatalf("identity A has no session with the server: %v", err)
	}

	// Identity B holds a session of its own that names A's server-side
	// session as the peer's nonce, so its general message is signed over
	// A's session nonce, which is the message the rule exists to refuse.
	_, _, walletB := newKeyWallet(t)
	sessionsB := auth.NewSessionManager()
	rawNonce := make([]byte, 32)
	if _, err := rand.Read(rawNonce); err != nil {
		t.Fatal(err)
	}
	forged := &auth.PeerSession{
		IsAuthenticated: true,
		SessionNonce:    base64.StdEncoding.EncodeToString(rawNonce),
		PeerNonce:       sessionA.PeerNonce,
		PeerIdentityKey: serverKey,
	}
	if err := sessionsB.AddSession(forged); err != nil {
		t.Fatal(err)
	}
	peerB := auth.NewPeer(&auth.PeerOptions{Wallet: walletB, Transport: newCertificateHTTPTransport(t, client), SessionManager: sessionsB})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://anvil.test/listMessages", bytes.NewBufferString(`{"messageBox":"inbox"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	payload, err := authpayload.FromHTTPRequest(bytes.Repeat([]byte{7}, 32), req)
	if err != nil {
		t.Fatal(err)
	}
	// The transport reports the refusal as an error or not; what counts is
	// what the server answered.
	_ = peerB.ToPeerOnSession(t.Context(), payload, forged.SessionNonce)

	got := recorded.last()
	const want = `Unauthorized {"status":"error","code":"ERR_AUTH_FAILED","description":"Authentication failed"}`
	if got != want {
		t.Fatalf("identity B's message on A's session was answered %q, want %q", got, want)
	}
	for _, leak := range []string{"session-peer-mismatch", "Internal Server Error", "sender"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the refusal leaks %q: %s", leak, got)
		}
	}

	again := fetchWithCertificatePeer(t, peerA, "/listMessages", `{"messageBox":"inbox"}`)
	_ = again.Body.Close()
	if again.StatusCode != http.StatusOK {
		t.Fatalf("identity A's session stopped working after B's refused message: %d", again.StatusCode)
	}
}
