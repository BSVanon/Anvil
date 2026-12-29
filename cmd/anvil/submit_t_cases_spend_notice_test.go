package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/stretchr/testify/require"
)

type submitTRepeatSpend struct {
	engine.LookupService
}

func (s submitTRepeatSpend) OutputSpent(ctx context.Context, event *engine.OutputSpent) error {
	if err := s.LookupService.OutputSpent(ctx, event); err != nil {
		return err
	}
	return s.LookupService.OutputSpent(ctx, event)
}

func submitTRepeatSpendNotice(t *testing.T, _ string) error {
	run := func(t *testing.T, repeat bool) error {
		t.Helper()
		submitTSetup(t)
		dir := t.TempDir()
		submitTDeclaration(t, dir, false)
		reserved, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		addr := reserved.Addr().String()
		require.NoError(t, reserved.Close())
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"),
			fmt.Appendf(nil, `{"listen":%q}`, addr), 0o600))

		n := &faultNode{t: t, dir: dir, beforeOverlay: func(rt *nodeRuntime) { rt.initSidecars() }}
		n.start()
		registry := n.rt.sidecars
		entry := sidecar.DefaultEntry("fixture", "http://127.0.0.1:1")
		entry.Events = []string{"overlay.spent"}
		require.NoError(t, registry.Add(entry))
		secret, ok := sidecar.NewSecrets(dir).Secret(entry.Name)
		require.True(t, ok)
		control := registry.EnableControl(dir, "")
		defer control.Close()
		registry.ActivateControl()
		status, before := readEvents(t, addr, entry, secret, "limit=10", 1)
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, before)

		callback, ok := n.rt.v3Eng.GetLookupService(ship.Service)
		require.True(t, ok)
		if repeat {
			n.rt.v3Eng.RegisterLookupService(ship.Service, submitTRepeatSpend{callback})
		}
		parent := submitTTx(t, 2450)
		require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, parent))
		spender := submitTSpend(parent, submitTOutput(1000, script.OpFALSE))
		require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, spender))
		require.False(t, n.stored(submitTDeclared, identityTPoint(parent, 0)).Found)
		// Enqueue a distinct event after Submit returns. Its cursor fences the
		// original callback notices in the same journal subscription.
		registry.RecordSpent(submitTDeclared, parent.TxID().String(), 1, spender.TxID().String())
		var cursor uint64
		var events []sidecar.Event
		foundMarker := false
		for pageNumber := range 4 {
			query := fmt.Sprintf("limit=10&wait=3&after=%d", cursor)
			status, page := readEvents(t, addr, entry, secret, query, uint64(100+pageNumber))
			require.Equal(t, http.StatusOK, status)
			require.NotEmpty(t, page, "journal did not reach the spend marker")
			for _, event := range page {
				require.Equal(t, "overlay.spent", event.Family)
				cursor = event.Seq
				var fields struct{ Vout uint32 }
				require.NoError(t, json.Unmarshal(event.Data, &fields))
				if fields.Vout == 1 {
					foundMarker = true
					break
				}
				events = append(events, event)
				require.JSONEq(t, fmt.Sprintf(`{"topic":%q,"txid":%q,"vout":0,"spending_txid":%q}`,
					submitTDeclared, parent.TxID().String(), spender.TxID().String()), string(event.Data))
			}
			if foundMarker {
				break
			}
		}
		require.True(t, foundMarker, "journal did not reach the spend marker")
		require.NotEmpty(t, events, "successful spend must emit a notice")
		return faultCheckRule("ER5", fmt.Sprintf("spend callback emitted %d notices", len(events)), len(events) == 1)
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}
