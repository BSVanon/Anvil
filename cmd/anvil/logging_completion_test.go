package main

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type completionLogStorage struct {
	engine.Storage
	err error
}

func (s completionLogStorage) InsertOutputs(context.Context, string, *chainhash.Hash, []uint32, []*transaction.Outpoint, *transaction.Beef, []*chainhash.Hash) error {
	return s.err
}

func TestEngineFenceLogSurvivesDaemonHandlerChain(t *testing.T) {
	tx := submitTTx(t, 2500)
	n, _ := submitTNewFakeNode(t, identityTPoint(tx, 0), 0, submitTX)
	output, _ := captureEngineLog(t, 20)
	store := n.rt.v3Eng.Storage
	t.Cleanup(func() { n.rt.v3Eng.Storage = store })
	for _, failure := range []error{
		overlayctx.ErrAppliedInFlight,
		errors.Join(overlayctx.ErrAppliedInFlight, syscall.ENOSPC),
	} {
		n.rt.v3Eng.Storage = completionLogStorage{Storage: store, err: failure}
		_, _ = n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
	}
	require.Contains(t, output.String(), `msg="overlay submit hit the applied fence" error_class=applied_in_flight`)
	require.Contains(t, output.String(), `msg="failed to insert outputs"`)
}
