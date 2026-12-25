package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// statusAttempt is one CLI offline run whose wallet operation asks for the
// release checkpoint and stops right after it.
type statusAttempt struct {
	err                error
	prepared, released bool
}

func (f *offlineFixture) statusAttempt(t *testing.T) statusAttempt {
	t.Helper()
	lock, err := nodepost.LockDataDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	p, err := offlineAdvertPoster(f.cfg, f.chain, f.proofStore(t, f.parent), slog.New(slog.NewTextHandler(io.Discard, nil)), offlineTopic)
	if err != nil {
		t.Fatal(err)
	}
	var a statusAttempt
	_, a.err = p.ReplaceOfflineChecked(t.Context(), lock, offlineTopic, func(context.Context, nodepost.Candidate, *nodepost.Candidate, bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		a.prepared = true
		return func(_ context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
			if err := checkpoint(nil); err != nil {
				return nodepost.Candidate{}, err
			}
			a.released = true
			return nodepost.Candidate{}, errors.New("fixture stops after the release checkpoint")
		}, nil
	}, func(context.Context, nodepost.Candidate) bool {
		t.Fatal("wallet claim check was reached")
		return false
	})
	return a
}

// counted wraps a reply and counts its requests.
func counted(n *atomic.Int32, reply func() (int, string)) func() (int, string) {
	return func() (int, string) {
		n.Add(1)
		return reply()
	}
}

func arcRecord(txid, status, extra string) string {
	return `{"txid":"` + txid + `","txStatus":"` + status + `"` + extra + `}`
}

// Fix 5 item 2: offline eligibility asks every configured status-capable
// source about the original's journal txid and refuses on any mined
// indication, or when none answers cleanly, before any strict spend check.
// Every request's host is asserted.
func TestOfflineOriginalStatusCheck(t *testing.T) {
	for _, mode := range []string{"changing-arc", "mined-no-height", "raw-missing", "submission-only", "arc-503", "control-clean"} {
		t.Run(mode, func(t *testing.T) {
			f := newOfflineFixture(t)
			original := f.original.TxID().String()
			routes := offlineRoutes{"bb.invalid": {}, "arc.invalid": {}}
			var arcAsked, spentAsked, statusAsked, otherAsked atomic.Int32
			arcReply := offlineReply(http.StatusNotFound, "")
			f.cfg.Providers.Order = []string{"bananablocks"}
			f.cfg.ARC.Enabled = true
			f.cfg.ARC.Broadcasters = []config.BroadcasterConfig{{Kind: txrelay.BroadcasterARC, URL: "http://arc.invalid"}}
			allowed := []string{"arc.invalid", "bb.invalid"}
			want := nodepost.ErrReportedMined
			f.originalInFolder(t)
			switch mode {
			case "changing-arc":
				// Answered by request kind, not call order: the status check
				// sees MINED 900005, every other ARC lookup SEEN_ON_NETWORK.
				arcReply = func() (int, string) {
					if statusCheckRequest() {
						statusAsked.Add(1)
						return http.StatusOK, arcRecord(original, "MINED", `,"blockHash":"`+strings.Repeat("ab", 32)+`","blockHeight":900005`)
					}
					otherAsked.Add(1)
					return http.StatusOK, arcRecord(original, "SEEN_ON_NETWORK", "")
				}
			case "mined-no-height":
				arcReply = offlineReply(http.StatusOK, arcRecord(original, "MINED", ""))
			case "raw-missing":
				f.cfg.Content.TxFolder = ""
				arcReply = offlineReply(http.StatusOK, arcRecord(original, "MINED", `,"blockHeight":900005`))
			case "submission-only":
				f.cfg.ARC.Broadcasters = []config.BroadcasterConfig{{Kind: txrelay.BroadcasterBananaBlocks, URL: "http://bbcast.invalid"}}
				allowed, want = []string{"bb.invalid"}, nodepost.ErrStatusUnavailable
			case "arc-503":
				arcReply, want = offlineReply(http.StatusServiceUnavailable, ""), nodepost.ErrStatusUnavailable
			case "control-clean":
				f.cfg.Providers.Order = []string{"whatsonchain", "bananablocks"}
				routes["woc.invalid"] = map[string]func() (int, string){}
				allowed = append(allowed, "woc.invalid")
				arcReply, want = offlineReply(http.StatusOK, arcRecord(original, "SEEN_ON_NETWORK", "")), nil
			}
			routes["arc.invalid"]["/v1/tx/"+original] = counted(&arcAsked, arcReply)
			f.staleUnspent(routes, mode == "control-clean")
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
			if want == nil {
				if !a.prepared || !a.released || spentAsked.Load() != 6 {
					t.Fatalf("control: prepared=%v released=%v spent checks=%d err=%v", a.prepared, a.released, spentAsked.Load(), a.err)
				}
				return
			}
			if a.prepared || a.released || !errors.Is(a.err, want) || a.err.Error() != want.Error() || spentAsked.Load() != 0 || nodepost.RecoveryInterrupted(f.dir) {
				t.Fatalf("%s: prepared=%v released=%v spent checks=%d err=%v, want %v", mode, a.prepared, a.released, spentAsked.Load(), a.err, want)
			}
			if (mode == "changing-arc" || mode == "arc-503") && arcAsked.Load() < 2 {
				t.Fatalf("%s: ARC asked %d times, want at least two", mode, arcAsked.Load())
			}
			if mode == "changing-arc" && (statusAsked.Load() != 1 || otherAsked.Load() < 1) {
				t.Fatalf("changing-arc: status check asked %d times, other lookups %d", statusAsked.Load(), otherAsked.Load())
			}
		})
	}
}
