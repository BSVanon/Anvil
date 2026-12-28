package p2p

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/libsv/go-p2p/wire"
)

func closedLoopbackPeer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return ln.Addr().String()
}

type cancelOnMonitorLog struct {
	slog.Handler
	message string
	cancel  context.CancelFunc
}

func (h cancelOnMonitorLog) Handle(ctx context.Context, record slog.Record) error {
	err := h.Handler.Handle(ctx, record)
	if strings.HasPrefix(record.Message, h.message) {
		h.cancel()
	}
	return err
}

func TestLogLeakMempoolMonitorPeer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		addr   func(*testing.T) string
		finish string
		want   []string
	}{
		{"dial", closedLoopbackPeer, "mempool monitor connect failed", []string{"mempool monitor connect failed", "error_class=connect"}},
		{"disconnect", mockBSVNode, "mempool monitor disconnected", []string{"mempool monitor connected", "mempool monitor read error", "error_class=read", "mempool monitor disconnected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := logaddr.Current()
			logaddr.SetMode(logaddr.Off)
			t.Cleanup(func() { logaddr.SetMode(before) })
			capture := testlog.Start(t)
			addr := tc.addr(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			logger := slog.New(cancelOnMonitorLog{slog.Default().Handler(), tc.finish, cancel})
			m := NewMempoolMonitor(addr, wire.MainNet, nil, 0, nil, logger)
			m.StartWithReconnect(ctx, time.Hour)
			logs := capture.Finish().AnvilLog
			for _, want := range tc.want {
				if !strings.Contains(logs, want) {
					t.Errorf("missing %q in %s", want, logs)
				}
			}
			if strings.Contains(logs, addr) || strings.Contains(logs, "error=") {
				t.Errorf("raw address or error in %s", logs)
			}
		})
	}
}

func TestLogLeakBlockFetcherPeers(t *testing.T) {
	before := logaddr.Current()
	logaddr.SetMode(logaddr.Off)
	t.Cleanup(func() { logaddr.SetMode(before) })
	capture := testlog.Start(t)
	closed, peer := closedLoopbackPeer(t), mockBSVNode(t)
	f := NewBlockTxFetcher([]string{closed, peer}, slog.Default())
	f.network = wire.MainNet
	const blockHash = "123abc123abc123a0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := f.FetchTxFromBlock("unused", blockHash); err == nil {
		t.Fatal("expected both peer attempts to fail")
	}
	logs := capture.Finish().AnvilLog
	for _, want := range []string{"fetching block", "block fetch connect failed", "block fetch failed", "error_class=connect", "error_class=fetch"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing %q in %s", want, logs)
		}
	}
	if strings.Contains(logs, closed) || strings.Contains(logs, peer) || strings.Contains(logs, "error=") || strings.Contains(logs, blockHash[:16]) {
		t.Errorf("raw address, error or block hash in %s", logs)
	}
}
