package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const sidecarWirePaidPath = "/headers/tip"

func captureUnusedSidecarWire(t *testing.T, reg *sidecar.Registry, hs *headers.Store, conf string) []sidecarWireObservation {
	t.Helper()
	key, pub := ec.PrivateKeyFromBytes([]byte{1})
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	var heartbeat *envelope.Envelope
	publisher := feeds.NewPublisher(key, store, func(env *envelope.Envelope) { heartbeat = env }, "node", "fixture-version", slog.Default())
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // RunHeartbeat publishes once before checking cancellation.
	publisher.RunHeartbeat(ctx, time.Minute, feeds.HeartbeatSources{
		HeightFn:   hs.Tip,
		PeersFn:    func() int { return 2 },
		TopicsFn:   func() map[string]int { return map[string]int{"sample:public": 1} },
		ServicesFn: func() []sidecar.Advertisement { return reg.Advertisements(false) },
	})
	require.NotNil(t, heartbeat)
	require.NoError(t, heartbeat.Validate())
	heartbeat.Timestamp = 1
	heartbeat.Payload = regexp.MustCompile(`"ts":[0-9]+`).ReplaceAllString(heartbeat.Payload, `"ts":1`)
	heartbeat.Sign(key)
	heartbeatWire, err := json.Marshal(heartbeat)
	require.NoError(t, err)

	cfg, err := config.Load(conf)
	require.NoError(t, err)
	now := time.Unix(1700000000, 0)
	inputs := baseDoctorInputs(cfg)
	setParityOuterEdges(&inputs, now)
	const price = 10
	nodeWallet := wallet.NewTestWallet(t, key)
	nodeWallet.OnInternalizeAction().ReturnSuccess(&wallet.InternalizeActionResult{Accepted: true})
	srv := api.NewServer(api.ServerConfig{
		AuthToken: cfg.API.AuthToken, HeaderStore: hs, DataDir: t.TempDir(), IdentityPub: pub.ToDERHex(),
		Admin: api.AdminConfig{Doctor: inputs}, Wallet: &fundedParityWallet{Interface: nodeWallet},
		EndpointPrices: map[string]int{sidecarWirePaidPath: price}, PayeeScriptHex: parityPayeeScript(),
		Earnings: api.EarningsServerConfig{PaymentScripts: newPaymentTestNodeWallet(t).PaymentScripts()},
	})
	t.Cleanup(srv.Close)
	srv.SetSidecars(reg)
	srv.SetAdminDoctorSources(func() []string { return nil }, inputs.CertificateState, inputs.TXTLookup)
	var cli bytes.Buffer
	printDoctorReportJSONTo(&cli, conf, func(loaded *config.Config) doctor.Inputs {
		inputs := cliDoctorInputs(loaded)
		setParityOuterEdges(&inputs, now)
		return inputs
	})
	adminReq := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	adminReq.Header.Set("X-Anvil-Auth", cfg.API.AuthToken)
	adminReply := httptest.NewRecorder()
	srv.Handler().ServeHTTP(adminReply, adminReq)
	require.Equal(t, http.StatusOK, adminReply.Code)
	observations := []sidecarWireObservation{
		{Label: "unused heartbeat", Bytes: string(heartbeatWire)},
		{Label: "unused cli doctor row IDs", Bytes: sidecarWireDoctorIDs(t, cli.Bytes())},
		{Label: "unused admin doctor row IDs", Bytes: sidecarWireDoctorIDs(t, adminReply.Body.Bytes())},
	}
	return append(observations, captureSidecarWirePayment(t, srv.Handler())...)
}

func sidecarWireDoctorIDs(t *testing.T, raw []byte) string {
	t.Helper()
	var report doctor.Report
	require.NoError(t, json.Unmarshal(raw, &report))
	require.NotEmpty(t, report.Results)
	ids := make([]string, 0, len(report.Results))
	for _, row := range report.Results {
		ids = append(ids, row.ID)
	}
	wire, err := json.Marshal(ids)
	require.NoError(t, err)
	return string(wire)
}

func captureSidecarWirePayment(t *testing.T, handler http.Handler) []sidecarWireObservation {
	t.Helper()
	clientKey, _ := ec.PrivateKeyFromBytes([]byte{2})
	clientWallet := wallet.NewTestWallet(t, clientKey)
	clientWallet.OnCreateAction().Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
		require.Len(t, args.Outputs, 1)
		lock := script.Script(args.Outputs[0].LockingScript)
		tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: args.Outputs[0].Satoshis, LockingScript: &lock})
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		raw, err := beef.AtomicBytes(tx.TxID())
		return &wallet.CreateActionResult{Tx: raw}, err
	})
	var mu sync.Mutex
	var observations []sidecarWireObservation
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		var requestBody []byte
		if req.Body != nil {
			var err error
			requestBody, err = io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(requestBody))
		}
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		label := "unused " + req.Method + " " + req.URL.Path
		observations = append(observations, sidecarWireObservation{
			Label: label + " request", Headers: normalizeSidecarWireHeaders(req.Header),
			Bytes: normalizeSidecarWireJSON(string(requestBody)),
		}, sidecarWireObservation{
			Label: label + " reply", Code: rec.Code, Headers: normalizeSidecarWireHeaders(rec.Header()),
			Bytes: normalizeSidecarWireJSON(rec.Body.String()),
		})
		return rec.Result(), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := authhttp.New(clientWallet, authhttp.WithHttpClientTransport(transport), authhttp.WithoutLogging())
	reply, err := client.Fetch(ctx, "http://fixture.invalid"+sidecarWirePaidPath, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	require.NoError(t, err)
	require.NoError(t, reply.Body.Close())
	require.Equal(t, http.StatusOK, reply.StatusCode)
	require.Equal(t, "10", reply.Header.Get("X-BSV-Payment-Satoshis-Paid"))
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, observations, 6)
	require.Contains(t, observations[0].Bytes, `"messageType":"initialRequest"`)
	require.Contains(t, observations[1].Bytes, `"messageType":"initialResponse"`)
	require.Equal(t, http.StatusPaymentRequired, observations[3].Code)
	require.NotEmpty(t, observations[3].Headers.Get("X-BSV-Payment-Derivation-Prefix"))
	require.NotEmpty(t, observations[4].Headers.Get(api.HeaderBSVPayment))
	return observations
}

// AuthFetch verifies the live signatures and the node settles the payment
// against a test wallet. Keep the field names and framing of random values.
var (
	sidecarWireVariableJSON = regexp.MustCompile(`("(nonce|initialNonce|yourNonce|derivationPrefix|derivationSuffix|transaction|payee_locking_script_hex)":)"[^"]+"`)
	sidecarWireSignature    = regexp.MustCompile(`"signature":\[[0-9,]+\]`)
)

func normalizeSidecarWireJSON(value string) string {
	value = sidecarWireVariableJSON.ReplaceAllString(value, `${1}"fixture"`)
	return sidecarWireSignature.ReplaceAllString(value, `"signature":[48]`)
}

func normalizeSidecarWireHeaders(header http.Header) http.Header {
	out := header.Clone()
	for name, values := range out {
		switch strings.ToLower(name) {
		case brc104.HeaderNonce, brc104.HeaderYourNonce, brc104.HeaderSignature, brc104.HeaderRequestID,
			"x-bsv-payment-derivation-prefix":
			for i, value := range values {
				if value != "" {
					values[i] = "fixture"
				}
			}
		case strings.ToLower(api.HeaderBSVPayment):
			for i, value := range values {
				values[i] = normalizeSidecarWireJSON(value)
			}
		}
	}
	return out
}
