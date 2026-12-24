package main

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// legacyUHRPAdmittedByWiredNode wires the overlay from cfg the way the daemon
// does and asks the node's own tm_uhrp whether a current submission of a legacy
// advert is admitted.
func legacyUHRPAdmittedByWiredNode(t *testing.T, cfg *config.Config) int {
	t.Helper()
	dir := t.TempDir()
	cfg.Node.DataDir = dir
	cfg.Overlay.Enabled = true
	hs, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := &nodeRuntime{cfg: cfg, logger: logger, headerStore: hs, broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, logger)}
	rt.addCleanup(func() { _ = hs.Close() })
	rt.wireOverlay()
	t.Cleanup(rt.close)

	legacy, err := topics.BuildUHRPScript(topics.HashContent([]byte("wired default")), "https://legacy.example.test/a", "text/plain")
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: script.NewFromBytes(legacy)})
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	manager, ok := rt.v3Eng.GetTopicManager(topics.UHRPTopicName)
	require.True(t, ok)
	admit, err := manager.IdentifyAdmissibleOutputs(topics.WithCurrentSubmission(context.Background()), beef, tx.TxID(), nil)
	require.NoError(t, err)
	return len(admit.OutputsToAdmit)
}

// The daemon's default config admits a new legacy UHRP advert; the key set to
// false makes the node's tm_uhrp refuse it.
func TestWireOverlayUHRPLegacyAdmitKey(t *testing.T) {
	cfg, err := config.Parse(nil)
	require.NoError(t, err)
	require.Equal(t, 1, legacyUHRPAdmittedByWiredNode(t, cfg), "the default config must admit a new legacy advert")

	cfg, err = config.Parse([]byte("[overlay]\nuhrp_legacy_admit = false\n"))
	require.NoError(t, err)
	require.Equal(t, 0, legacyUHRPAdmittedByWiredNode(t, cfg), "uhrp_legacy_admit = false must refuse it")
}
