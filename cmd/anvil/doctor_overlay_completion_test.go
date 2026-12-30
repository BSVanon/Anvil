package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/stretchr/testify/require"
)

func TestDoctorOverlayCompletionReportsBusy(t *testing.T) {
	tx := submitTTx(t, 2401)
	point := identityTPoint(tx, 0)
	n, probe := submitTNewFakeNode(t, point, -1, submitTX)
	_ = submitTSendHistorical(t, n, submitTX, tx)
	require.Positive(t, probe.callCount())
	observer := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
	entered, held, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	observer.admit = func(ctx context.Context, _ *engine.OutputAdmittedByTopic) error {
		close(entered)
		return faultAwait(ctx, held)
	}
	go func() {
		defer close(done)
		v3engine.RetryOwedDue(t.Context(), n.rt.v3Eng, time.Unix(1_700_000_000, 0))
	}()
	defer func() {
		release()
		require.NoError(t, faultAwait(t.Context(), done))
	}()
	require.NoError(t, faultAwait(t.Context(), entered))

	server := httptest.NewServer(n.handler)
	defer server.Close()
	cfg := &config.Config{}
	cfg.Overlay.Enabled = true
	cfg.API.AuthToken = faultOperatorToken
	out := captureStdout(t, func() {
		doctorOverlayCompletionStep(doctorOptions{yes: true}, cfg, server.URL)
	})
	require.Contains(t, out, "overlay index completion repair busy, retry")

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	out = captureStdout(t, func() {
		doctorOverlayCompletionStep(doctorOptions{yes: true}, cfg, unavailable.URL)
	})
	require.Contains(t, out, "overlay index completion repair unavailable")
}
