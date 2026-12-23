package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type advertPostingNetwork struct {
	channelsCLIChain
	post func(context.Context, []byte) (*txrelay.BroadcastResult, error)
}

func (advertPostingNetwork) PinRootAtDepth(context.Context, *chainhash.Hash, uint32, uint32) func() {
	return nil
}

func (advertPostingNetwork) FetchBEEFQuiet(context.Context, string) ([]byte, string, error) {
	return nil, "", nil
}

func (n advertPostingNetwork) BroadcastBEEFThroughWalk(ctx context.Context, raw []byte) (*txrelay.BroadcastResult, error) {
	return n.post(ctx, raw)
}

func (advertPostingNetwork) SnapshotChange(context.Context, nodepost.Candidate) ([]nodepost.Change, error) {
	return []nodepost.Change{{Index: 0, Prefix: "prefix", Suffix: "suffix"}}, nil
}

func (advertPostingNetwork) MergeMined(context.Context, nodepost.Candidate, []byte, nodepost.ProofPin) error {
	return errors.New("unexpected mined candidate")
}

func (advertPostingNetwork) RetireConflict(context.Context, nodepost.Candidate, string, nodepost.ProofPin) error {
	return errors.New("unexpected conflict")
}

func newAdvertTestPoster(dir string) *nodepost.Poster {
	n := advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}}
	return nodepost.Open(dir, 2, nodepost.Dependencies{Headers: n, Wallet: n})
}

func (w *advertActionWallet) actionState(_ context.Context, ref []byte, txid *chainhash.Hash) api.AdvertActionState {
	switch {
	case string(ref) != w.reference:
		return ""
	case w.aborted:
		return api.AdvertActionAborted
	case txid == nil:
		return api.AdvertActionUnsigned
	default:
		return api.AdvertActionNoSend
	}
}

type advertUncertainPoster struct {
	*nodepost.Poster
	key, txid string
}

func (p *advertUncertainPoster) Submit(ctx context.Context, key string, raw []byte, ref string, funding []string) (string, error) {
	id, err := p.Poster.Submit(ctx, key, raw, ref, funding)
	if err != nil {
		return id, err
	}
	p.key, p.txid = key, id
	return "", nodepost.ErrDurability
}

func TestAdvertRevokeSubmitWriteFailureAndAbortRetry(t *testing.T) {
	for _, transient := range []bool{false, true} {
		name := "abort-confirmed"
		if transient {
			name = "abort-retried"
		}
		t.Run(name, func(t *testing.T) {
			f := newAdvertAdminFixture(t)
			outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
			if transient {
				// Signing fails after the shared reservation is durable.
				f.adv.Wallet = advertStopBeforeSign{Interface: f.wallet}
				f.wallet.abortErr = errors.New("temporary wallet outage")
			} else {
				// A definite write failure precedes signing.
				lock := filepath.Join(f.ops.DataDir, "nodepost-journal.lock")
				if err := os.Mkdir(lock, 0700); err != nil {
					t.Fatal(err)
				}
			}
			first := f.postOutpoint(t, outpoint)
			want := http.StatusUnprocessableEntity
			if transient {
				want = http.StatusServiceUnavailable
			}
			if first.Code != want || strings.Contains(first.Body.String(), "txid") || f.wallet.abortCalls != 1 || f.wallet.sendCalls != 0 {
				t.Fatalf("definite write failure = %d %s, aborts %d, sends %d", first.Code, first.Body, f.wallet.abortCalls, f.wallet.sendCalls)
			}
			if f.wallet.aborted == transient {
				t.Fatalf("unexpected abort confirmation %v", f.wallet.aborted)
			}
			f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, outpoint)
			if transient {
				f.wallet.abortErr = nil
				if err := f.ops.RecoverRevocation(t.Context()); err != nil || f.wallet.abortCalls != 2 || !f.wallet.aborted {
					t.Fatalf("retry did not confirm abort: %v, calls %d", err, f.wallet.abortCalls)
				}
			}
		})
	}
}

func TestAdvertRevokeDurabilityRepeat(t *testing.T) {
	f := newAdvertAdminFixture(t)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	p := &advertUncertainPoster{Poster: f.ops.Poster}
	f.ops.Posting = p
	first := f.postOutpoint(t, outpoint)
	if first.Code != 503 || strings.Contains(first.Body.String(), "txid") || p.txid == "" {
		t.Fatalf("unknown durability exposed a receipt: %d %s", first.Code, first.Body)
	}
	response := f.postOutpoint(t, outpoint)
	if pendingAdvertID(t, response.Code, response.Body.Bytes()) != p.txid {
		t.Fatalf("repeat did not recover the durable txid: %d %s", response.Code, response.Body)
	}
	// Once settled, the repeat publishes it and confirms.
	settleAdvertEntries(t, f.ops.DataDir)
	response = f.postOutpoint(t, outpoint)
	if response.Code != 200 || !strings.Contains(response.Body.String(), p.txid) ||
		f.wallet.signCalls != 1 || f.wallet.abortCalls != 0 || f.wallet.sendCalls != 0 {
		t.Fatalf("settled repeat did not confirm the durable txid: %d %s", response.Code, response.Body)
	}
}

func TestAdvertRevokeCancelledRepeatReturnsDurableReceipt(t *testing.T) {
	f := newAdvertAdminFixture(t)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	signed := f.postOutpoint(t, outpoint)
	pendingAdvertID(t, signed.Code, signed.Body.Bytes())
	settleAdvertEntries(t, f.ops.DataDir)
	first := f.postOutpoint(t, outpoint)
	if first.Code != http.StatusOK {
		t.Fatalf("settled withdrawal returned %d %s", first.Code, first.Body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, advertRevokePath,
		strings.NewReader(`{"outpoints":["`+outpoint.String()+`"]}`))
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+advertTestToken)
	req.Header.Set("Content-Type", "application/json")
	repeat := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(repeat, req)
	if repeat.Code != http.StatusOK || repeat.Body.String() != first.Body.String() || f.wallet.signCalls != 1 {
		t.Fatalf("cancelled repeat returned %d %s, signs %d", repeat.Code, repeat.Body, f.wallet.signCalls)
	}
}

func TestAdvertRevokeStartupResumesReservedModuleEntry(t *testing.T) {
	f := newAdvertAdminFixture(t)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	p := &advertUncertainPoster{Poster: f.ops.Poster}
	f.ops.Posting = p
	f.ops.Trackers = map[string][]string{"tm_ship": {"https://track.invalid"}}
	first := f.postOutpoint(t, outpoint)
	if first.Code != 503 || p.txid == "" {
		t.Fatalf("expected durable module entry with reserved withdrawal: %d %s", first.Code, first.Body)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, outpoint)
	cfg := &config.Config{}
	cfg.Node.PublicURL, cfg.Node.DataDir = f.adv.HostingURL, f.ops.DataDir
	cfg.Overlay.SHIPTrackers = []string{"https://track.invalid"}
	var deliveries []string
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		tx, err := transaction.NewTransactionFromBEEF(raw)
		if err != nil {
			return nil, err
		}
		deliveries = append(deliveries, tx.TxID().String())
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(trackerSteak(r))), Header: make(http.Header), Request: r}, nil
	}))
	posts := make(chan string, 2)
	n := advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}, post: func(_ context.Context, raw []byte) (*txrelay.BroadcastResult, error) {
		tx, err := transaction.NewTransactionFromBEEF(raw)
		if err != nil {
			return nil, err
		}
		posts <- tx.TxID().String()
		return &txrelay.BroadcastResult{Accepted: true, TxID: tx.TxID().String()}, nil
	}}
	reopened := nodepost.Open(cfg.Node.DataDir, 2, nodepost.Dependencies{Headers: n, Wallet: n, Broadcaster: n, Proofs: n})
	rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng, shipStore: f.seed.ship,
		slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: reopened}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		reopened.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.actionState, nil)
	t.Cleanup(rt.close)
	var posted string
	select {
	case posted = <-posts:
	case <-ctx.Done():
		t.Fatal("the shared poster did not post on startup")
	}
	// Posted but not settled, the withdrawal is published nowhere yet.
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, outpoint)
	if posted != p.txid || len(posts) != 0 || len(deliveries) != 0 ||
		f.wallet.signCalls != 1 || f.wallet.abortCalls != 0 || f.wallet.sendCalls != 0 {
		t.Fatalf("startup posted %q with %d extra posts, deliveries %v; sign/abort/send %d/%d/%d",
			posted, len(posts), deliveries, f.wallet.signCalls, f.wallet.abortCalls, f.wallet.sendCalls)
	}
	f.server = f.newServer(t, rt.advertOps, false)
	list := f.request(t, "GET", "/admin/adverts", "127.0.0.1:1", advertTestToken, nil)
	var reply api.AdvertList
	if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &reply) != nil || len(reply.Withdrawals) != 1 ||
		reply.Withdrawals[0].TxID != p.txid || string(reply.Withdrawals[0].State) != "submitted" || reply.Withdrawals[0].Chain != "pending" {
		t.Fatalf("list did not report module status: %d %s", list.Code, list.Body)
	}
	settleAdvertEntries(t, cfg.Node.DataDir)
	if err := rt.advertOps.RetryDelivery(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	assertAdvertDone(t, cfg.Node.DataDir, p.txid)
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	if len(deliveries) != 1 || deliveries[0] != p.txid || f.wallet.signCalls != 1 || f.wallet.abortCalls != 0 {
		t.Fatalf("settled withdrawal deliveries %v; sign/abort %d/%d", deliveries, f.wallet.signCalls, f.wallet.abortCalls)
	}
	list = f.request(t, "GET", "/admin/adverts", "127.0.0.1:1", advertTestToken, nil)
	reply = api.AdvertList{}
	if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &reply) != nil || len(reply.Withdrawals) != 1 ||
		reply.Withdrawals[0].TxID != p.txid || string(reply.Withdrawals[0].State) != "done" {
		t.Fatalf("list did not report the completed withdrawal: %d %s", list.Code, list.Body)
	}
}

func (f *advertAdminFixture) postOutpoint(t *testing.T, outpoint transaction.Outpoint) *httptest.ResponseRecorder {
	t.Helper()
	return f.request(t, "POST", advertRevokePath, "127.0.0.1:1", advertTestToken,
		map[string]any{"outpoints": []string{outpoint.String()}})
}
