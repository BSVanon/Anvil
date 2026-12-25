package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// statusCheckRequest reports whether the running request is the original's
// status check (QueryStatusEachContext) rather than a proof or walk lookup.
// The test transport answers on the requesting goroutine.
func statusCheckRequest() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "txrelay.(*ARCClient).QueryStatusEachContext") {
			return true
		}
		if !more {
			return false
		}
	}
}

// Fix 6 item 5: tests that pin the status walk. Every status-capable ARC
// endpoint is asked; a bound reply naming a block in any form, with any
// status word that claims one or none at all, and in any txid case, is
// mined; a broadcaster's 404 is no answer; the tx-info source's 404 is clean.
// Every request's host is asserted.
func TestOfflineOriginalStatusWalk(t *testing.T) {
	height := `,"blockHeight":900005`
	cases := []struct {
		name    string
		replies map[string]func(original string) (int, string) // ARC host to its status reply
		woc     bool                                           // whatsonchain in the order, tx-info 404
		want    error                                          // nil: clean, proceeds to the strict checks
	}{
		{name: "g-second-endpoint-mined", replies: map[string]func(string) (int, string){
			"arc-a.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "SEEN_ON_NETWORK", "") },
			"arc-b.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "MINED", height) },
		}, want: nodepost.ErrReportedMined},
		{name: "h-seen-with-height", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "SEEN_ON_NETWORK", height) },
		}, want: nodepost.ErrReportedMined},
		{name: "i-arc-404-only", replies: map[string]func(string) (int, string){
			"arc.invalid": func(string) (int, string) { return http.StatusNotFound, "" },
		}, want: nodepost.ErrStatusUnavailable},
		{name: "j-arc-404-tx-info-404", replies: map[string]func(string) (int, string){
			"arc.invalid": func(string) (int, string) { return http.StatusNotFound, "" },
		}, woc: true},
		{name: "k-immutable", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "IMMUTABLE", "") },
		}, woc: true, want: nodepost.ErrReportedMined},
		{name: "k-confirmed", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "CONFIRMED", "") },
		}, woc: true, want: nodepost.ErrReportedMined},
		{name: "k-stump-processing", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(o, "STUMP_PROCESSING", "") },
		}, woc: true, want: nodepost.ErrReportedMined},
		{name: "l-height-no-status", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, `{"txid":"` + o + `","blockHeight":900005}` },
		}, woc: true, want: nodepost.ErrReportedMined},
		{name: "l-bsv-broadcaster-height-no-status", replies: map[string]func(string) (int, string){
			"bsvb.invalid": func(o string) (int, string) { return http.StatusOK, `{"txid":"` + o + `","blockHeight":900005}` },
		}, woc: true, want: nodepost.ErrReportedMined},
		{name: "m-upper-case-txid", replies: map[string]func(string) (int, string){
			"arc.invalid": func(o string) (int, string) { return http.StatusOK, arcRecord(strings.ToUpper(o), "MINED", "") },
		}, woc: true, want: nodepost.ErrReportedMined},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOfflineFixture(t)
			original := f.original.TxID().String()
			f.originalInFolder(t)
			f.cfg.ARC.Enabled = true
			f.cfg.ARC.Broadcasters = nil
			f.cfg.Providers.Order = []string{"bananablocks"}
			routes := offlineRoutes{"bb.invalid": {}}
			allowed := []string{"bb.invalid"}
			if tc.woc {
				f.cfg.Providers.Order = []string{"whatsonchain", "bananablocks"}
				routes["woc.invalid"] = map[string]func() (int, string){}
				allowed = append(allowed, "woc.invalid")
			}
			asked := map[string]*atomic.Int32{}
			for _, host := range []string{"arc.invalid", "arc-a.invalid", "arc-b.invalid", "bsvb.invalid"} {
				reply := tc.replies[host]
				if reply == nil {
					continue
				}
				kind, path := txrelay.BroadcasterARC, "/v1/tx/"+original
				if host == "bsvb.invalid" {
					kind, path = txrelay.BroadcasterBSVBroadcaster, "/tx/"+original
				}
				f.cfg.ARC.Broadcasters = append(f.cfg.ARC.Broadcasters, config.BroadcasterConfig{Kind: kind, URL: "http://" + host})
				asked[host] = new(atomic.Int32)
				routes[host] = map[string]func() (int, string){path: func(n *atomic.Int32) func() (int, string) {
					return func() (int, string) {
						if statusCheckRequest() {
							n.Add(1)
						}
						return reply(original)
					}
				}(asked[host])}
				allowed = append(allowed, host)
			}
			var spentAsked atomic.Int32
			f.staleUnspent(routes, tc.woc)
			for host, paths := range routes {
				for path, reply := range paths {
					if strings.Contains(path, "/spen") {
						routes[host][path] = counted(&spentAsked, reply)
					}
				}
			}
			f.serve(t, routes)
			a := f.statusAttempt(t)
			f.requireHosts(t, allowed...)
			for host, n := range asked {
				if n.Load() != 1 {
					t.Fatalf("status check asked %s %d times, want once", host, n.Load())
				}
			}
			if tc.want == nil {
				if !a.prepared || !a.released || spentAsked.Load() != 6 {
					t.Fatalf("clean: prepared=%v released=%v spent checks=%d err=%v", a.prepared, a.released, spentAsked.Load(), a.err)
				}
				return
			}
			if a.prepared || a.released || !errors.Is(a.err, tc.want) || a.err.Error() != tc.want.Error() || spentAsked.Load() != 0 || nodepost.RecoveryInterrupted(f.dir) {
				t.Fatalf("prepared=%v released=%v spent checks=%d err=%v, want %v", a.prepared, a.released, spentAsked.Load(), a.err, tc.want)
			}
		})
	}
}

// Fix 6 item 6: a status check that does not end clean writes one line
// naming its refusal code, so the operator can tell an outage from a mined
// report when a rerun ends in another code; a clean check writes none.
func TestOfflineOriginalStatusNotice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(string) (int, string)
		want  string
	}{
		{name: "unavailable", reply: func(string) (int, string) { return http.StatusServiceUnavailable, "" },
			want: "original status check: " + nodepost.ErrStatusUnavailable.Error() + "\n"},
		{name: "mined", reply: func(o string) (int, string) { return http.StatusOK, arcRecord(o, "MINED", "") },
			want: "original status check: " + nodepost.ErrReportedMined.Error() + "\n"},
		{name: "clean", reply: func(o string) (int, string) { return http.StatusOK, arcRecord(o, "SEEN_ON_NETWORK", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOfflineFixture(t)
			original := f.original.TxID().String()
			f.cfg.ARC.Enabled = true
			f.cfg.ARC.Broadcasters = []config.BroadcasterConfig{{Kind: txrelay.BroadcasterARC, URL: "http://arc.invalid"}}
			f.cfg.Providers.Order = []string{"bananablocks"}
			f.serve(t, offlineRoutes{"bb.invalid": {}, "arc.invalid": {"/v1/tx/" + original: func() (int, string) { return tc.reply(original) }}})
			_, fetcher, err := offlineSpendChecker(f.cfg, f.chain, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			var notice bytes.Buffer
			offlineStatus{fetcher: fetcher, notice: &notice}.OriginalStatus(t.Context(), original)
			f.requireHosts(t, "arc.invalid")
			if notice.String() != tc.want {
				t.Fatalf("notice %q, want %q", notice.String(), tc.want)
			}
		})
	}
}
