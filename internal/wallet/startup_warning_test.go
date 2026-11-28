package wallet

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func TestWalletStartupWarnsOnceWithoutBroadcaster(t *testing.T) {
	infra := newTestInfra(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), nil, logger)
	nw, err := New(testWIF, t.TempDir(), infra.hs, infra.ps, broadcaster, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	nw.Close()
	if count := strings.Count(logs.String(), "node wallet has no transaction broadcaster configured"); count != 1 {
		t.Fatalf("startup warning count=%d logs=%q", count, logs.String())
	}
}
