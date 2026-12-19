package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// sidecarEventProbe grants a side-car payment.received and returns the
// journal plus a reader that long-polls the control listener for the events.
func sidecarEventProbe(t *testing.T) (*sidecar.Journal, func() []sidecar.Event) {
	t.Helper()
	dir := t.TempDir()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	registry := sidecar.New(dir, nil)
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	entry := sidecar.DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"payment.received"}
	require.NoError(t, registry.Add(entry))
	secret, ok := sidecar.NewSecrets(dir).Secret(entry.Name)
	require.True(t, ok)
	var ids atomic.Uint64
	client := &http.Client{Timeout: 6 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	request := func() *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/sidecar/v1/events?wait=3", nil)
		require.NoError(t, err)
		fields := sidecar.RequestFields{
			Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery, Name: entry.Name,
			Timestamp: time.Now().Unix(), RequestID: fmt.Sprintf("%016x", ids.Add(1)), BodySHA256: sha256.Sum256(nil),
		}
		req.Header.Set(sidecar.HeaderName, entry.Name)
		req.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
		req.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
		req.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(secret, fields))
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	read := func() []sidecar.Event {
		t.Helper()
		for range 5 {
			resp := request()
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			if resp.StatusCode == http.StatusServiceUnavailable {
				require.Contains(t, string(body), "ERR_SIDECAR_JOURNAL_OPENING")
				require.Equal(t, "1", resp.Header.Get("Retry-After"))
				time.Sleep(time.Second)
				continue
			}
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var page struct{ Events []sidecar.Event }
			require.NoError(t, json.Unmarshal(body, &page))
			return page.Events
		}
		t.Fatal("sidecar journal did not open")
		return nil
	}
	return control.Journal(), read
}

func requirePaymentEvent(t *testing.T, events []sidecar.Event, route string, sats int, txid string) {
	t.Helper()
	require.Len(t, events, 1)
	require.Equal(t, "payment.received", events[0].Family)
	want, err := json.Marshal(map[string]any{"route": route, "sats": sats, "txid": txid})
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(events[0].Data))
}

func TestSidecarEventAtBRC121Payment(t *testing.T) {
	journal, read := sidecarEventProbe(t)
	f := newBRC121Fix(t, 100)
	f.pg.SetSidecarEvents(journal)
	req := httptest.NewRequest(http.MethodGet, brc121Path, nil)
	req.Pattern = "GET /data"
	req.RemoteAddr = "10.0.0.1:1"
	for k, v := range f.payment(t, 100, brc121Pay{}) {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.pg.Middleware(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	encoded := w.Header().Get(HeaderX402Receipt)
	require.NotEmpty(t, encoded)
	receipt := decodeReceiptHeader(t, encoded)
	requirePaymentEvent(t, read(), "/data", receipt.Satoshis, receipt.TxID)
}

func TestSidecarEventAtChannelPayment(t *testing.T) {
	journal, read := sidecarEventProbe(t)
	f := newChannelPaidFixture(t)
	f.srv.SetSidecarPaymentEvents(journal)
	paid := f.update(1, 5, nil)
	require.Equal(t, http.StatusOK, paid.Code, paid.Body.String())
	record, _ := f.store.Get(f.channelID)
	requirePaymentEvent(t, read(), channelPaidPath, 5, record.DepositTxID)
}

func TestSidecarEventAtBRC105Payment(t *testing.T) {
	journal, read := sidecarEventProbe(t)
	serverKey, _, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	nodeWallet.OnInternalizeAction().ReturnSuccess(&wallet.InternalizeActionResult{Accepted: true})
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientWallet.OnCreateAction().Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
		return brc105RequestedPayment(t, args), nil
	})
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir(),
	})
	require.NotNil(t, gate)
	require.NotNil(t, gate.brc105)
	t.Cleanup(gate.close)
	gate.SetSidecarEvents(journal)
	authMW := middleware.NewAuth(nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	paid := gate.Middleware(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("paid")) })
	server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = "GET /paid" // The server's mux sets this in the daemon.
		paid(w, r)
	})))
	t.Cleanup(server.Close)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	envelope, err := parseBRC105Payment(capture.payment())
	require.NoError(t, err)
	parsed, err := parseBRC121BEEF(envelope.Transaction)
	require.NoError(t, err)
	requirePaymentEvent(t, read(), "/paid", 10, parsed.Subject.String())
}

func decodeReceiptHeader(t *testing.T, encoded string) X402Receipt {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var receipt X402Receipt
	require.NoError(t, json.Unmarshal(raw, &receipt))
	return receipt
}
