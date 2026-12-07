package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// answerLog keeps the status and body of every answer to a path.
type answerLog struct {
	path    string
	mu      sync.Mutex
	answers []string
	codes   []int
}

func (a *answerLog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.path != "" && r.URL.Path != a.path {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		a.mu.Lock()
		a.answers = append(a.answers, rec.Body.String())
		a.codes = append(a.codes, rec.Code)
		a.mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

type unavailableWatcher struct{ apiCertWatcher }

func (unavailableWatcher) Watch(string, string) error { return errors.New("watch capacity reached") }

// A certificate exchange whose revocation watch is unavailable gets the coded
// 503 from the real middleware and real gate, and never the raw error text.
func TestBRC31WatchUnavailableCertificateExchangeGetsCoded503(t *testing.T) {
	srv, clientWallet, _ := certificateTestServerWithWatcher(t, 1, unavailableWatcher{}, true)
	log := answerLog{path: "/.well-known/auth"}
	transport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, log.wrap(srv.Handler())))
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: clientWallet, Transport: transport})
	if res, err := requestWithCertificatePeer(t.Context(), peer, "/listMessages", `{"messageBox":"inbox"}`); err == nil {
		_ = res.Body.Close()
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	found := false
	for i, body := range log.answers {
		lower := strings.ToLower(body)
		if strings.Contains(lower, "capacity") || strings.Contains(lower, "internal server error") || strings.Contains(lower, "revocation watch is unavailable:") {
			t.Fatalf("answer leaks raw text: %d %s", log.codes[i], body)
		}
		if log.codes[i] == http.StatusServiceUnavailable && strings.Contains(body, `"ERR_CERTIFICATE_WATCH_UNAVAILABLE"`) &&
			strings.Contains(body, "The certificate revocation watch is unavailable.") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no coded 503 among the handshake answers: %v %q", log.codes, log.answers)
	}
}

// signFailWallet fails the node's signatures once armed, which makes the
// middleware's own response signing fail after the application handler ran.
type signFailWallet struct {
	sdkwallet.Interface
	armed atomic.Bool
}

func (w *signFailWallet) CreateSignature(ctx context.Context, args sdkwallet.CreateSignatureArgs, originator string) (*sdkwallet.CreateSignatureResult, error) {
	if w.armed.Load() {
		return nil, errors.New("secret signing failure detail")
	}
	return w.Interface.CreateSignature(ctx, args, originator)
}

// When the middleware fails after the application handler succeeded, its 5xx
// is the middleware's and gets the fixed answer.
func TestBRC31PostHandlerMiddlewareFailureGetsFixedUnauthorized(t *testing.T) {
	_, nodeHex, base := newKeyWallet(t)
	nodeWallet := &signFailWallet{Interface: base}
	srv, _ := buildTestServerBRC31WithIdentity(t, nodeHex, nodeWallet, nil)
	var log answerLog
	_, _, wallet := newKeyWallet(t)
	client := authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: log.wrap(srv.Handler())}))
	fetch := func() {
		res, err := client.Fetch(t.Context(), "http://node.test/listMessages", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"messageBox":"inbox"}`),
		})
		if err == nil {
			_ = res.Body.Close()
		}
	}
	fetch()
	nodeWallet.armed.Store(true)
	log.mu.Lock()
	log.answers, log.codes = nil, nil
	log.mu.Unlock()
	fetch()
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.codes) == 0 {
		t.Fatal("no answer recorded")
	}
	for i, body := range log.answers {
		if log.codes[i] >= 500 || strings.Contains(strings.ToLower(body), "sign") {
			t.Fatalf("post-handler failure leaked: %d %s", log.codes[i], body)
		}
	}
	if log.codes[0] != http.StatusUnauthorized {
		t.Fatalf("first answer = %d %q, want the fixed 401", log.codes[0], log.answers[0])
	}
}
