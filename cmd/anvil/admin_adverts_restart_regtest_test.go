package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestAdvertRegtestRecovery(t *testing.T) {
	rpc := requireAdvertRegtest(t)
	for _, name := range []string{"first-signed-write-failed", "restored-signed-reservation-after-abort-failure", "restored-confirmed-abort", "restored-mismatched-txid"} {
		t.Run(name, func(t *testing.T) {
			f := newAdvertAdminFixture(t)
			t.Cleanup(func() { assertNoLegacyAdvertFiles(t, f.ops.DataDir) })
			nw, chain, walk, posts, fund := openAdvertRegtestWallet(t, f, rpc)
			w := nw.Wallet()
			f.adv.Wallet, f.eng.ChainTracker = w, chain
			f.eng.Broadcaster = &advertAcceptingBroadcaster{}
			ship, _ := rpc.mintAdverts(t, f)
			deps := nodepost.Dependencies{Wallet: nw, Headers: chain, Broadcaster: walk, Proofs: rpc}
			f.ops.ActionState = func(ctx context.Context, ref []byte, id *chainhash.Hash) api.AdvertActionState {
				return api.AdvertActionState(nw.AdvertWithdrawalState(ctx, ref, id, federation.ManualRevocationLabel))
			}
			cfg := &config.Config{}
			cfg.Node.PublicURL, cfg.Node.DataDir = f.adv.HostingURL, f.ops.DataDir
			cfg.Overlay.SHIPTrackers = []string{"https://tracker.invalid"}
			f.ops.Trackers = map[string][]string{"tm_ship": cfg.Overlay.SHIPTrackers}
			var deliveries []string
			netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "127.0.0.1" && r.URL.Path == "/v1/tx" {
					return http.DefaultTransport.RoundTrip(r)
				}
				if r.URL.Host != "tracker.invalid" || r.URL.Path != "/submit" || r.Header.Get("X-Topics") != `["tm_ship"]` {
					t.Fatalf("unexpected tracker request: %s", r.URL)
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				deliveries = append(deliveries, advertTestTaggedID(t, overlay.TaggedBEEF{Beef: raw}))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(trackerSteak(r))), Header: make(http.Header), Request: r}, nil
			}))
			path := filepath.Join(cfg.Node.DataDir, "nodepost.json")
			lock := filepath.Join(cfg.Node.DataDir, "nodepost-journal.lock")
			poster := &advertCaptureSubmit{Poster: nodepost.Open(cfg.Node.DataDir, 2, deps)}
			state := f.ops.ActionState
			f.wirePosting(t, poster.Poster, cfg)
			f.ops.ActionState = state
			f.ops.Trackers = map[string][]string{"tm_ship": cfg.Overlay.SHIPTrackers}
			f.ops.Posting = poster
			var saved []byte
			aborter := &advertTransientAbort{Interface: w}
			signer := &advertCaptureAction{Interface: aborter}
			f.adv.Wallet = signer
			firstWrite := name == "first-signed-write-failed"
			var fault string
			failWrite := func(faultPath string) {
				var err error
				saved, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(faultPath, faultPath+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(faultPath, 0700); err != nil {
					t.Fatal(err)
				}
				fault = faultPath
			}
			if firstWrite {
				signer.afterSign = func() {
					if err := os.Rename(path, path+".reserved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
					fault = path
				}
			} else {
				poster.beforeSubmit = func() { failWrite(lock) }
			}

			fundingAvailable := func() bool {
				return slices.ContainsFunc(regtestAdvertSpendables(t, w), func(out wallet.Output) bool {
					return out.Outpoint.Txid == *fund.TxID()
				})
			}
			if !fundingAvailable() {
				t.Fatal("funding input unavailable before withdrawal")
			}
			first := f.postOutpoint(t, ship)
			const wantAborts = 0
			// Continue on the base so the restored-journal case also exercises posting.
			if first.Code != http.StatusServiceUnavailable || strings.Contains(first.Body.String(), "txid") ||
				!strings.Contains(first.Body.String(), "pending, repeat the same request") {
				t.Errorf("uncertain withdrawal returned %d %s", first.Code, first.Body)
			}
			if signer.signed == nil || signer.creates != 1 || signer.signs != 1 || aborter.calls != wantAborts ||
				fundingAvailable() || len(posts.posted()) != 0 {
				t.Fatalf("expected one held signed action before restart, actions %d/%d/%d, posts %v",
					signer.creates, signer.signs, aborter.calls, posts.posted())
			}
			id := signer.signed.Txid.String()
			if fault == "" {
				t.Fatal("did not exercise the write fault")
			}
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			if firstWrite {
				if err := os.Rename(path+".reserved", path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Rename(lock+".saved", lock); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, saved, 0600); err != nil {
					t.Fatal(err)
				}
			}

			reopened := nodepost.Open(cfg.Node.DataDir, 2, deps)
			confirmedAbort := name == "restored-confirmed-abort"
			if confirmedAbort {
				entries, err := reopened.Entries()
				if err != nil || len(entries) != 1 || entries[0].AbortPending {
					t.Fatalf("test requires a restored pre-abort intent: %v", err)
				}
				res, err := w.AbortAction(t.Context(), wallet.AbortActionArgs{Reference: []byte(entries[0].Intent.Reference)}, "")
				if err != nil || res == nil || !res.Aborted {
					t.Fatalf("confirm abort of never-posted action: %v", err)
				}
			}
			mismatch := name == "restored-mismatched-txid"
			rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng, shipStore: f.seed.ship,
				slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: reopened}
			rt.wireAdminAdvertisements(signer, f.ops.ActionState, func(ctx context.Context, ref []byte) ([]byte, *chainhash.Hash) {
				raw, id := nw.AdvertWithdrawalSigned(ctx, ref, federation.ManualRevocationLabel)
				if mismatch {
					return raw, fund.TxID()
				}
				return raw, id
			})
			t.Cleanup(rt.close)
			f.server = f.newServer(t, rt.advertOps, false)
			if mismatch {
				res := f.postOutpoint(t, ship)
				if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), `"journal":"blocked"`) ||
					len(posts.posted()) != 0 || len(deliveries) != 0 {
					t.Fatalf("mismatched restore did not block: %d %s", res.Code, res.Body)
				}
				return
			}
			wantBuilds := 1
			if confirmedAbort {
				if nodepost.HasPostingState(cfg.Node.DataDir) || !fundingAvailable() {
					t.Fatal("confirmed abort did not release the restored reservation")
				}
				res := f.postOutpoint(t, ship)
				if pendingAdvertID(t, res.Code, res.Body.Bytes()) == id || signer.signed.Txid.String() == id {
					t.Fatalf("released selection did not build a new withdrawal: %d %s", res.Code, res.Body)
				}
				id = signer.signed.Txid.String()
				wantBuilds++
			}
			// Recovered but not settled: published nowhere yet.
			if entries, err := reopened.Entries(); err != nil || len(entries) != 1 || entries[0].Original.TxID != id || entries[0].LocalAdmitted {
				t.Fatalf("transaction %s was not durably kept unpublished: %v", id, err)
			}
			f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
			if err := reopened.Process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(posts.posted(), []string{id}) || len(deliveries) != 0 ||
				signer.creates != wantBuilds || signer.signs != wantBuilds || aborter.calls != wantAborts {
				t.Fatalf("startup posts %v, deliveries %v, wallet calls %d/%d/%d", posts.posted(), deliveries, signer.creates, signer.signs, aborter.calls)
			}
			rpc.mine(t, 1, regtestAdvertMiner(t))
			assertAdvertMined(t, rpc, id)
			rpc.seedHeaders(t, chain)
			if err := reopened.Process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := rt.advertOps.RetryDelivery(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			assertAdvertDone(t, cfg.Node.DataDir, id)
			f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`)
			if !slices.Equal(deliveries, []string{id}) {
				t.Fatalf("settled withdrawal deliveries %v", deliveries)
			}
		})
	}
}

func assertAdvertMined(t *testing.T, rpc advertRegtestRPC, id string) {
	t.Helper()
	var mined struct{ Confirmations int }
	if raw := rpc.must(t, "getrawtransaction", id, "1"); json.Unmarshal([]byte(raw), &mined) != nil || mined.Confirmations < 1 {
		t.Fatalf("withdrawal %s was not mined", id)
	}
}

type advertCaptureAction struct {
	wallet.Interface
	creates, signs int
	signed         *wallet.SignActionResult
	afterSign      func()
}

func (w *advertCaptureAction) CreateAction(ctx context.Context, args wallet.CreateActionArgs, originator string) (*wallet.CreateActionResult, error) {
	if args.Options != nil && len(args.Options.SendWith) != 0 {
		return nil, errors.New("unexpected SendWith")
	}
	w.creates++
	return w.Interface.CreateAction(ctx, args, originator)
}

func (w *advertCaptureAction) SignAction(ctx context.Context, args wallet.SignActionArgs, originator string) (*wallet.SignActionResult, error) {
	w.signs++
	result, err := w.Interface.SignAction(ctx, args, originator)
	if err == nil {
		w.signed = result
		if w.afterSign != nil {
			w.afterSign()
		}
	}
	return result, err
}

type advertCaptureSubmit struct {
	*nodepost.Poster
	beforeSubmit func()
}

func (p *advertCaptureSubmit) Submit(ctx context.Context, key string, raw []byte, ref string, funding []string) (string, error) {
	if p.beforeSubmit != nil {
		p.beforeSubmit()
	}
	return p.Poster.Submit(ctx, key, raw, ref, funding)
}
