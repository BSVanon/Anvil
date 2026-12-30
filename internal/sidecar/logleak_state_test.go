package sidecar

import (
	"log/slog"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakSidecarStateUsesFixedCodes(t *testing.T) {
	capture := testlog.Start(t)
	registry := New(t.TempDir(), slog.Default())
	sentinels := testlog.For("sidecar state failure")
	registry.rejectState(stateError(StateLock))
	registry.rejectState(stateError(sentinels.Path))
	output := capture.Finish()
	testlog.Check(t, sentinels.InOutput(output))
	require.Contains(t, output.Log, StateLock)
	require.Contains(t, output.Log, StateMigration)
}
