package api

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type brc31CountingReader struct {
	remaining int64
	read      atomic.Int64
}

func (r *brc31CountingReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	for i := range p {
		p[i] = '0'
	}
	r.remaining -= int64(len(p))
	r.read.Add(int64(len(p)))
	return len(p), nil
}

// unsignedBRC31IdentityKey is a fresh compressed public key for requests that
// carry BRC-31 headers but no valid signature.
var unsignedBRC31IdentityKey = func() string {
	k, err := ec.NewPrivateKey()
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(k.PubKey().Compressed())
}()

func setUnsignedBRC31Headers(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-BSV-Auth-Version", "0.1")
	r.Header.Set("X-BSV-Auth-Request-ID", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	r.Header.Set("X-BSV-Auth-Identity-Key", unsignedBRC31IdentityKey)
	r.Header.Set("X-BSV-Auth-Signature", "00")
	r.Header.Set("X-BSV-Auth-Nonce", "AAAA")
	r.Header.Set("X-BSV-Auth-Your-Nonce", "AAAA")
}

func concreteBRC31Path(pattern string) string {
	path := strings.SplitN(pattern, " ", 2)[1]
	replacer := strings.NewReplacer(
		"{txid}", strings.Repeat("0", 64),
		"{entry}", "entry.invalid",
		"{identity}", strings.Repeat("0", 66),
		"{domain}", "entry.invalid",
	)
	return replacer.Replace(path)
}

func brc31TestMux(patterns ...string) *http.ServeMux {
	mux := http.NewServeMux()
	for _, pattern := range patterns {
		mux.Handle(pattern, http.NotFoundHandler())
	}
	return mux
}

// TestBRC31PreAuthBodiesAreBounded is the permanent form of the probe that
// demonstrated a 256 MiB unsigned body being consumed before verification.
func TestBRC31PreAuthBodiesAreBounded(t *testing.T) {
	const attackSize = int64(256 << 20)
	s := &Server{}
	for pattern, spec := range brc31BodyRoutes {
		pattern, spec := pattern, spec
		t.Run(strings.ReplaceAll(pattern, " ", "_"), func(t *testing.T) {
			reader := &brc31CountingReader{remaining: attackSize}
			method := strings.SplitN(pattern, " ", 2)[0]
			req := httptest.NewRequest(method, concreteBRC31Path(pattern), reader)
			setUnsignedBRC31Headers(req)
			response := httptest.NewRecorder()
			s.boundBRC31Body(brc31TestMux(pattern), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("oversize request reached auth middleware")
			})).ServeHTTP(response, req)

			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
			if got, max := reader.read.Load(), spec.route.MaxBody+(64<<10); got > max {
				t.Fatalf("read %d bytes, want at most cap + 64 KiB (%d)", got, max)
			}
			if strings.Contains(response.Body.String(), req.URL.Path) {
				t.Fatalf("response disclosed request path: %q", response.Body.String())
			}
		})
	}
}

func TestBRC31FullChainPreAuthBodiesAreBounded(t *testing.T) {
	const attackSize = int64(256 << 20)
	_, _, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet})
	t.Cleanup(srv.Close)
	for _, pattern := range []string{"POST /sendMessage", "PATCH /admin/settings"} {
		pattern := pattern
		t.Run(strings.ReplaceAll(pattern, " ", "_"), func(t *testing.T) {
			reader := &brc31CountingReader{remaining: attackSize}
			parts := strings.SplitN(pattern, " ", 2)
			req := httptest.NewRequest(parts[0], parts[1], reader)
			setUnsignedBRC31Headers(req)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, req)

			max := brc31BodyRoutes[pattern].route.MaxBody + (64 << 10)
			if got := reader.read.Load(); got > max {
				t.Fatalf("read %d bytes, want at most cap + 64 KiB (%d)", got, max)
			}
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestBRC31DeclaredOversizeBodiesAreRefusedUnreadWithCORS(t *testing.T) {
	guard := routeguard.New(32<<20, 1, 2, 20*time.Millisecond)
	held := make([]*routeguard.Ticket, 0, routeguard.ReadPermits)
	for i := range routeguard.ReadPermits {
		req := httptest.NewRequest(http.MethodGet, "/held", nil)
		req.RemoteAddr = fmt.Sprintf("198.51.%d.%d:1234", i/256, i%256)
		ticket, err := guard.Begin(httptest.NewRecorder(), req, true)
		if err != nil {
			t.Fatalf("saturate guard permit %d: %v", i, err)
		}
		held = append(held, ticket)
	}
	t.Cleanup(func() {
		for _, ticket := range held {
			ticket.Close()
		}
	})
	srv := &Server{brc31BodyGuard: guard}
	mux := brc31TestMux("POST /sendMessage", "POST /.well-known/auth")
	handler := brc31CORS(srv.boundBRC31Body(mux, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("declared oversize request reached auth middleware")
	})))
	for _, test := range []struct {
		method string
		path   string
		cap    int64
	}{
		{http.MethodPost, "/sendMessage", maxSendMessageBody},
		{http.MethodPost, "/.well-known/auth", maxBRC31HandshakeBody},
	} {
		reader := &brc31CountingReader{remaining: test.cap + 1}
		req := httptest.NewRequest(test.method, test.path, reader)
		req.ContentLength = test.cap + 1
		setUnsignedBRC31Headers(req)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusRequestEntityTooLarge || reader.read.Load() != 0 {
			t.Errorf("%s: status=%d read=%d, want 413 and zero", test.path, response.Code, reader.read.Load())
		}
		if got := response.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("%s: CORS origin = %q, want *", test.path, got)
		}
	}
}

func TestBRC31BodyBoundLeavesTokenRequestsUntouched(t *testing.T) {
	reader := &brc31CountingReader{remaining: 1 << 20}
	req := httptest.NewRequest(http.MethodPut, "/admin/tx/"+strings.Repeat("0", 64), reader)
	original := req.Body
	called := false
	(&Server{}).boundBRC31Body(brc31TestMux("PUT /admin/tx/{txid}"), http.HandlerFunc(func(_ http.ResponseWriter, got *http.Request) {
		called = true
		if got.Body != original || reader.read.Load() != 0 {
			t.Errorf("token request body was replaced or read")
		}
	})).ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("token request did not reach the existing middleware")
	}
}

func TestBRC31BodyBoundPreservesSignedPayload(t *testing.T) {
	body := adminTxTestRaw(71)
	req := httptest.NewRequest(http.MethodPut, "/admin/tx/"+strings.Repeat("0", 64), bytes.NewReader(body))
	req.ContentLength = 0 // AuthFetch's deserialized signed-request representation.
	setUnsignedBRC31Headers(req)
	requestID := make([]byte, 32)
	want, err := authpayload.FromHTTPRequest(requestID, req)
	if err != nil {
		t.Fatal(err)
	}
	(&Server{}).boundBRC31Body(brc31TestMux("PUT /admin/tx/{txid}"), http.HandlerFunc(func(_ http.ResponseWriter, got *http.Request) {
		actual, err := authpayload.FromHTTPRequest(requestID, got)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual, want) {
			t.Fatalf("bounded request changed signed payload: got %x want %x", actual, want)
		}
	})).ServeHTTP(httptest.NewRecorder(), req)
}

func TestBRC31BodyBoundUsesSharedGuardForConcurrentBigBodies(t *testing.T) {
	g := routeguard.New(32<<20, 1, 2, 20*time.Millisecond)
	s := &Server{brc31BodyGuard: g}
	entered := make(chan struct{})
	release := make(chan struct{})
	handler := s.boundBRC31Body(brc31TestMux("POST /sendMessage"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		req := httptest.NewRequest(http.MethodPost, "/sendMessage", strings.NewReader(strings.Repeat("0", int(routeguard.BigBody+1))))
		setUnsignedBRC31Headers(req)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-entered

	req := httptest.NewRequest(http.MethodPost, "/sendMessage", strings.NewReader(strings.Repeat("0", int(routeguard.BigBody+1))))
	setUnsignedBRC31Headers(req)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
		t.Errorf("second big body = %d Retry-After %q, want 503 with Retry-After", response.Code, response.Header().Get("Retry-After"))
	}
	close(release)
	<-firstDone
}

func TestBRC31BodyBoundRefusalsUseFixedWording(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		status     int
		message    string
		retryAfter bool
	}{
		{name: "too large", err: &http.MaxBytesError{Limit: 17}, status: http.StatusRequestEntityTooLarge, message: "request body too large"},
		{name: "busy", err: fmt.Errorf("private permit detail: %w", routeguard.ErrBusy), status: http.StatusServiceUnavailable, message: "server busy", retryAfter: true},
		{name: "timeout", err: fmt.Errorf("private pacing detail: %w", routeguard.ErrReadTimeout), status: http.StatusRequestTimeout, message: "request body timed out"},
		{name: "bad request", err: errors.New("private parse detail"), status: http.StatusBadRequest, message: "invalid request body"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			srv := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
			response := httptest.NewRecorder()
			srv.writeBRC31BodyError(response, test.err)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			wantBody := fmt.Sprintf("{\"error\":%q}\n", test.message)
			if response.Body.String() != wantBody {
				t.Fatalf("body = %q, want %q", response.Body.String(), wantBody)
			}
			if strings.Contains(response.Body.String(), test.err.Error()) {
				t.Fatalf("response exposed raw detail %q", test.err)
			}
			if got := response.Header().Get("Retry-After"); (got != "") != test.retryAfter {
				t.Fatalf("Retry-After = %q, expected presence %v", got, test.retryAfter)
			}
			logged := logs.String()
			wantLog := fmt.Sprintf(`msg="BRC-31 request body refused" status=%d error_class=other`, test.status)
			if !strings.Contains(logged, wantLog) {
				t.Fatalf("missing refusal diagnostic %q in %q", wantLog, logged)
			}
			if strings.Contains(logged, test.err.Error()) {
				t.Fatalf("log exposed raw refusal detail: %q", logged)
			}
		})
	}
}

func TestBRC31BodyRouteTableCoversEveryAuthenticatedRoute(t *testing.T) {
	srv, _ := buildTestServerBRC31(t,
		func(sdkwallet.Interface) CertificateAdmission {
			return CertificateAdmission{
				Gate:         apiCertificateGate(t, mustPrivateKey(t)),
				Registration: http.NotFoundHandler(),
			}
		},
		func(store *messaging.Store, _ string) MessagingPolicy {
			return MessagingPolicy{PrivateHomes: messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{})}
		},
	)
	registered := srv.brc31BodyPatterns

	var missing, extra []string
	for pattern := range registered {
		if _, ok := brc31BodyRoutes[pattern]; !ok {
			missing = append(missing, pattern)
		}
	}
	for pattern := range brc31BodyRoutes {
		if _, ok := registered[pattern]; !ok {
			extra = append(extra, pattern)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("body route table mismatch: missing=%v extra=%v", missing, extra)
	}
}
