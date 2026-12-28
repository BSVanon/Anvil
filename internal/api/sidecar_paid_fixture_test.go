package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// sidecarCall is one request the side-car upstream received.
type sidecarCall struct {
	method, path, query string
	header              http.Header
	body                []byte
}

// sidecarStub is a loopback side-car that records each forwarded request and
// answers it with reply (200 "served" when reply is nil).
type sidecarStub struct {
	mu     sync.Mutex
	calls  []sidecarCall
	reply  func(http.ResponseWriter, sidecarCall)
	server *httptest.Server
}

func newSidecarStub(t *testing.T, reply func(http.ResponseWriter, sidecarCall)) *sidecarStub {
	t.Helper()
	stub := &sidecarStub{reply: reply}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, _ := io.ReadAll(r.Body)
		call := sidecarCall{method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery, header: r.Header.Clone(), body: body}
		stub.mu.Lock()
		stub.calls = append(stub.calls, call)
		answer := stub.reply
		stub.mu.Unlock()
		if answer == nil {
			_, _ = io.WriteString(w, "served")
			return
		}
		answer(w, call)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *sidecarStub) setReply(reply func(http.ResponseWriter, sidecarCall)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply = reply
}

func (s *sidecarStub) recorded() []sidecarCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sidecarCall(nil), s.calls...)
}

// runSidecarRegistry configures one entry named x at upstream in a running
// registry and waits until its health probe passes.
func runSidecarRegistry(t *testing.T, upstream string, configure func(*sidecar.Entry)) (*sidecar.Registry, *sidecar.Secrets) {
	t.Helper()
	return runSidecarRegistryIn(t, t.TempDir(), upstream, configure)
}

func runSidecarRegistryIn(t *testing.T, dir, upstream string, configure func(*sidecar.Entry)) (*sidecar.Registry, *sidecar.Secrets) {
	t.Helper()
	registry := sidecar.New(dir, nil)
	entry := sidecar.DefaultEntry("x", upstream)
	if configure != nil {
		configure(&entry)
	}
	require.NoError(t, registry.Add(entry))
	startSidecarRegistryFor(t, registry, entry.Name)
	return registry, sidecar.NewSecrets(dir)
}

func startSidecarRegistry(t *testing.T, registry *sidecar.Registry) {
	t.Helper()
	startSidecarRegistryFor(t, registry, "x")
}

func startSidecarRegistryFor(t *testing.T, registry *sidecar.Registry, name string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return registry.Healthy(name) }, 3*time.Second, 5*time.Millisecond)
}

// paidSidecarFixture is a node with BRC-31, a payment gate taking BRC-105
// into a recording node wallet, an operator identity and priced storage
// (newPaidStorageFixture), with one side-car x configured on it.
type paidSidecarFixture struct {
	*storageUploadFixture
	stub        *sidecarStub
	secrets     *sidecar.Secrets
	registryDir string
}

func newPaidSidecarFixture(t *testing.T, configure func(*sidecar.Entry), reply func(http.ResponseWriter, sidecarCall)) *paidSidecarFixture {
	t.Helper()
	return newPaidSidecarFixtureWithConfig(t, configure, reply, nil)
}

// newPaidSidecarFixtureWithConfig is newPaidSidecarFixture with server knobs.
func newPaidSidecarFixtureWithConfig(t *testing.T, configure func(*sidecar.Entry), reply func(http.ResponseWriter, sidecarCall),
	server func(*ServerConfig)) *paidSidecarFixture {
	t.Helper()
	f := &paidSidecarFixture{storageUploadFixture: newPaidStorageFixtureWithConfig(t, paidStorageRate, server), stub: newSidecarStub(t, reply)}
	f.registryDir = t.TempDir()
	registry, secrets := runSidecarRegistryIn(t, f.registryDir, f.stub.server.URL, configure)
	f.secrets = secrets
	f.srv.SetSidecars(registry)
	return f
}

// sidecarCapture records the payment a client sent and the first 402 it got.
type sidecarCapture struct {
	base       http.RoundTripper
	mu         sync.Mutex
	paid       string
	offer      *http.Response
	offerBytes []byte
}

func (c *sidecarCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	if payment := r.Header.Get(HeaderBSVPayment); payment != "" {
		c.mu.Lock()
		c.paid = payment
		c.mu.Unlock()
	}
	resp, err := c.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusPaymentRequired {
		body, _ := io.ReadAll(resp.Body)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		c.mu.Lock()
		if c.offer == nil {
			c.offer, c.offerBytes = resp, body
		}
		c.mu.Unlock()
	}
	return resp, err
}

func (c *sidecarCapture) payment() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paid
}

// fetch sends method path through AuthFetch as caller. It returns the
// status, the body and the capture; err is the client's own failure (it
// refuses an unsigned answer, or a 402 it cannot or will not pay).
func (f *paidSidecarFixture) fetch(t *testing.T, caller sdkwallet.Interface, method, path string, headers map[string]string, body []byte) (int, string, *sidecarCapture, error) {
	t.Helper()
	capture := &sidecarCapture{base: f.client.Transport}
	resp, err := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging()).Fetch(
		context.Background(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{Method: method, Headers: headers, Body: body})
	if err != nil {
		return 0, "", capture, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer), capture, nil
}

// verifiedCaller checks a forwarded request's signature with the side-car's
// secret and returns the caller it carries.
func verifiedCaller(t *testing.T, secrets *sidecar.Secrets, call sidecarCall) sidecar.Caller {
	t.Helper()
	h := call.header
	paid, err := strconv.ParseInt(h.Get(sidecar.HeaderSatoshisPaid), 10, 64)
	require.NoError(t, err)
	accepted, err := strconv.ParseBool(h.Get(sidecar.HeaderPaymentAccepted))
	require.NoError(t, err)
	timestamp, err := strconv.ParseInt(h.Get(sidecar.HeaderTimestamp), 10, 64)
	require.NoError(t, err)
	caller := sidecar.Caller{IdentityKey: h.Get(sidecar.HeaderIdentityKey), SatoshisPaid: paid, Accepted: accepted, Txid: h.Get(sidecar.HeaderPaymentTxid)}
	secret, ok := secrets.Secret("x")
	require.True(t, ok)
	fields := sidecar.Fields{Method: call.method, Path: call.path, RawQuery: call.query, Caller: caller,
		RequestID: h.Get(sidecar.HeaderRequestID), Timestamp: timestamp, BodySHA256: sha256.Sum256(call.body)}
	require.True(t, sidecar.Verify(secret, fields, h.Get(sidecar.HeaderSignature), time.Now(), 0), "forwarded request signature")
	return caller
}

// unpayingClient declines every payment its AuthFetch is asked to make.
type unpayingClient struct{ sdkwallet.Interface }

func (unpayingClient) CreateAction(context.Context, sdkwallet.CreateActionArgs, string) (*sdkwallet.CreateActionResult, error) {
	return nil, errors.New("this client does not pay")
}

func identityHex(t *testing.T, w sdkwallet.Interface) string {
	t.Helper()
	key, err := w.GetPublicKey(t.Context(), sdkwallet.GetPublicKeyArgs{IdentityKey: true}, "sidecar-test")
	require.NoError(t, err)
	return hex.EncodeToString(key.PublicKey.Compressed())
}

// paymentTxid is the txid of a BRC-105 payment header's transaction.
func paymentTxid(t *testing.T, header string) string {
	t.Helper()
	payment, err := parseBRC105Payment(header)
	require.NoError(t, err)
	parsed, err := parseBRC121BEEF(payment.Transaction)
	require.NoError(t, err)
	require.NotNil(t, parsed.Subject)
	return parsed.Subject.String()
}
