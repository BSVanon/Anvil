package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// offlineRoutes maps a host to its paths' replies. A listed host answers 404
// on any other path; an unlisted host is refused. Every host is recorded.
type offlineRoutes map[string]map[string]func() (int, string)

func (f *offlineFixture) serve(t *testing.T, routes offlineRoutes) {
	t.Helper()
	netguard.SetRoundTripperForTest(t, spentWireRoundTripper(func(r *http.Request) (*http.Response, error) {
		f.hosts.Store(r.URL.Host, true)
		paths, ok := routes[r.URL.Host]
		if !ok {
			return nil, errors.New("unexpected host " + r.URL.Host)
		}
		code, body := http.StatusNotFound, ""
		if reply := paths[r.URL.Path]; reply != nil {
			code, body = reply()
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
}

// requireHosts fails when any request went to a host outside allowed.
func (f *offlineFixture) requireHosts(t *testing.T, allowed ...string) {
	t.Helper()
	f.hosts.Range(func(host, _ any) bool {
		if !slices.Contains(allowed, host.(string)) {
			t.Errorf("a request reached %s, outside the configured sources %v", host, allowed)
		}
		return true
	})
}

// originalInFolder puts the original's raw bytes in a local tx folder.
func (f *offlineFixture) originalInFolder(t *testing.T) {
	t.Helper()
	dir := filepath.Join(f.dir, "txs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, f.original.TxID().String()+".tx"), f.original.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cfg.Content.TxFolder, f.cfg.Content.TxFolderMaxBytes = dir, 1<<20
}

// staleUnspent answers "unspent" for all three inputs at the configured
// spent-status providers, whatever the chain holds.
func (f *offlineFixture) staleUnspent(routes offlineRoutes, woc bool) {
	parent := f.parent.TxID().String()
	for vout := range 3 {
		v := string(rune('0' + vout))
		if woc {
			routes["woc.invalid"]["/tx/"+parent+"/"+v+"/spent"] = offlineReply(http.StatusNotFound, "")
		}
		routes["bb.invalid"]["/txo/"+parent+"/"+v+"/spend"] = offlineReply(http.StatusOK, `{"spent":false,"txid":"`+parent+`","vout":`+v+`}`)
	}
}

// runOffline runs the CLI's poster with a wallet preparation that stops
// before the wallet. It requires the journal unchanged and no marker, and
// reports the error and whether the preparation ran.
func (f *offlineFixture) runOffline(t *testing.T, proofs *spv.ProofStore) (error, bool) {
	t.Helper()
	journal := filepath.Join(f.dir, publication.JournalFileName)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := nodepost.LockDataDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, err := offlineAdvertPoster(f.cfg, f.chain, proofs, logger, offlineTopic)
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	id, err := p.ReplaceOfflineChecked(t.Context(), lock, offlineTopic, func(context.Context, nodepost.Candidate, *nodepost.Candidate, bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		reached = true
		return nil, errors.New("fixture stops before the wallet")
	}, func(context.Context, nodepost.Candidate) bool {
		t.Fatal("wallet claim check was reached")
		return false
	})
	after, readErr := os.ReadFile(journal)
	if id != "" || readErr != nil || !bytes.Equal(before, after) || nodepost.RecoveryInterrupted(f.dir) {
		t.Fatalf("offline run changed state: id=%q err=%v read=%v", id, err, readErr)
	}
	status, pending, statusErr := p.Status(offlineTopic)
	if statusErr != nil || !pending || status.Replacement != "" || status.TxID != f.original.TxID().String() {
		t.Fatalf("original entry changed: %+v %t %v", status, pending, statusErr)
	}
	return err, reached
}

func offlineMinedRecord(txid string) func() (int, string) {
	return offlineReply(http.StatusOK, `{"txid":"`+txid+`","blockhash":"`+strings.Repeat("ab", 32)+`","blockheight":900005,"confirmations":8}`)
}

// Fix 4 item 1: the original is in the tx folder, ARC is off, the configured
// tx-info mirror reports it mined at 900005 with eight confirmations, every
// proof request misses and the spent-output endpoints all answer a stale
// "unspent". The report vetoes the new build: recovery refuses with its fixed
// code before the wallet preparation runs. The variants use one stale
// spent-status provider with a separate height source: ARC reporting MINED
// without a merkle path, or a WhatsOnChain mirror left out of the provider
// order, which is never asked and refuses as no configured status source.
func TestOfflineRecoveryRefusesReportedMinedOriginal(t *testing.T) {
	for _, mode := range []string{"tx-info-mirror", "control-not-reported", "one-provider-arc-height", "one-provider-separate-woc-height"} {
		t.Run(mode, func(t *testing.T) {
			f := newOfflineFixture(t)
			f.originalInFolder(t)
			original := f.original.TxID().String()
			routes := offlineRoutes{"woc.invalid": {}, "bb.invalid": {}}
			allowed := []string{"woc.invalid", "bb.invalid"}
			want := nodepost.ErrReportedMined
			switch mode {
			case "tx-info-mirror":
				routes["woc.invalid"]["/tx/"+original] = offlineMinedRecord(original)
				f.staleUnspent(routes, true)
			case "control-not-reported":
				f.staleUnspent(routes, true)
				want = nil
			case "one-provider-arc-height":
				f.cfg.Providers.Order = []string{"bananablocks"}
				f.cfg.ARC.Enabled = true
				f.cfg.ARC.Broadcasters = []config.BroadcasterConfig{{Kind: txrelay.BroadcasterARC, URL: "http://arc.invalid"}}
				routes["arc.invalid"] = map[string]func() (int, string){"/v1/tx/" + original: offlineReply(http.StatusOK,
					`{"txid":"`+original+`","txStatus":"MINED","blockHash":"`+strings.Repeat("ab", 32)+`","blockHeight":900005}`)}
				f.staleUnspent(routes, false)
				allowed = []string{"arc.invalid", "bb.invalid"}
			case "one-provider-separate-woc-height":
				f.cfg.Providers.Order = []string{"bananablocks"}
				routes["woc.invalid"]["/tx/"+original] = offlineMinedRecord(original)
				f.staleUnspent(routes, false)
				allowed = []string{"bb.invalid"}
				want = nodepost.ErrStatusUnavailable
			}
			f.serve(t, routes)
			err, reached := f.runOffline(t, f.proofStore(t, f.parent))
			f.requireHosts(t, allowed...)
			if want == nil {
				if !reached {
					t.Fatalf("control did not reach the wallet preparation: %v", err)
				}
				return
			}
			if reached || !errors.Is(err, want) || !errors.Is(err, nodepost.ErrReplacement) || err.Error() != want.Error() {
				t.Fatalf("%s: reached=%v err=%v, want %v", mode, reached, err, want)
			}
		})
	}
}

// Fix 4 item 2: offline checks send requests only to the configured sources.
// Case 1: ARC off, only a private BananaBlocks mirror, the original's raw
// bytes local; no status source is configured, so recovery refuses with its
// fixed code rather than asking the public WhatsOnChain host. Case 2: both
// provider URLs overridden, no local proofs, input three reported spent by an
// unmined spender whose parent the verifier also needs; both lookups go to
// the configured WhatsOnChain mirror and the strict check refuses.
func TestOfflineRecoveryContactsOnlyConfiguredHosts(t *testing.T) {
	t.Run("private-mirror-only", func(t *testing.T) {
		f := newOfflineFixture(t)
		f.originalInFolder(t)
		f.cfg.Providers.Order, f.cfg.Providers.WhatsOnChainURL = []string{"bananablocks"}, ""
		routes := offlineRoutes{"bb.invalid": {}}
		f.staleUnspent(routes, false)
		f.serve(t, routes)
		err, reached := f.runOffline(t, f.proofStore(t, f.parent))
		f.requireHosts(t, "bb.invalid")
		if reached || !errors.Is(err, nodepost.ErrStatusUnavailable) {
			t.Fatalf("private mirror only: reached=%v err=%v", reached, err)
		}
	})
	t.Run("spender-and-parent", func(t *testing.T) {
		f := newOfflineFixture(t)
		parent, spender := f.parent.TxID().String(), f.spender.TxID().String()
		routes := offlineRoutes{"woc.invalid": {}, "bb.invalid": {}}
		f.staleUnspent(routes, true)
		routes["woc.invalid"]["/tx/"+parent+"/2/spent"] = offlineReply(http.StatusOK, `{"txid":"`+spender+`","vin":0,"status":"confirmed"}`)
		routes["woc.invalid"]["/tx/"+spender+"/hex"] = offlineReply(http.StatusOK, f.spender.Hex())
		routes["woc.invalid"]["/tx/"+parent+"/hex"] = offlineReply(http.StatusOK, f.parent.Hex())
		for _, txid := range []string{spender, parent} {
			reply := offlineReply(http.StatusOK, `{"txid":"`+spender+`","blockheight":0}`)
			if txid == parent {
				reply = offlineReply(http.StatusOK, `{"txid":"`+parent+`","blockhash":"`+strings.Repeat("cd", 32)+`","blockheight":900000,"confirmations":13}`)
			}
			routes["woc.invalid"]["/tx/"+txid] = func() (int, string) {
				f.status.Store(txid, true)
				return reply()
			}
		}
		f.serve(t, routes)
		if _, err := os.Lstat(filepath.Join(f.dir, "proofs")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture has a proof directory: %v", err)
		}
		err, reached := f.runOffline(t, nil)
		f.requireHosts(t, "woc.invalid", "bb.invalid")
		if reached || !errors.Is(err, nodepost.ErrReplacement) {
			t.Fatalf("reported spender: reached=%v err=%v", reached, err)
		}
		for _, txid := range []string{spender, parent} {
			if _, ok := f.status.Load(txid); !ok {
				t.Fatalf("the status lookup for %s did not reach the configured mirror", txid)
			}
		}
	})
}
