package wallet

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"gorm.io/gorm"
)

func TestNodePostPairDepthAtMerge(t *testing.T) {
	f := newNoSendLifecycle(t)
	f.build(t)
	n := &nodePostRegtest{noSendNetwork: f.network}
	dir := t.TempDir()
	p := regtestPoster(dir, f, n, f.wallet)
	original := submitRegtestAdvert(t, p, f)
	n.tip += 2
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.wallet.Close()
	offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	replacement, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF))
	offline.Close()
	lock.Close()
	if err != nil || replacement == "" || replacement == original {
		t.Fatalf("offline replacement: %q %v", replacement, err)
	}
	f.open(t)
	p = regtestPoster(dir, f, n, f.wallet)
	if err := n.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	n.noSendNetwork.mine(t, f.raw.TxID())
	n.tip += 5
	var rolledBack bool
	if err := f.wallet.provider.Database.DB.Callback().Query().After("gorm:query").Register("test:rollback-after-action-query", func(*gorm.DB) {
		if !rolledBack {
			rolledBack = true
			n.mu.Lock()
			n.tip--
			n.mu.Unlock()
		}
	}); err != nil {
		t.Fatal(err)
	}
	processRegtestAdvert(t, p)
	if !rolledBack || !p.Pending(nodePostTopic) {
		t.Fatalf("expected rollback with a pending recovery pair: rollback=%t pending=%t", rolledBack, p.Pending(nodePostTopic))
	}
	f.requireFunding(t, false, "")
	if f.storedAction(t).Status != wdk.TxStatusNoSend || f.known(t, original).Status != wdk.ProvenTxStatusNoSend ||
		f.known(t, replacement).Status != wdk.ProvenTxStatusNoSend {
		t.Fatal("recovery pair changed wallet state at depth five")
	}
}

type rollbackPostingHeaders struct {
	*headers.Store
	target     uint32
	armed      bool
	rollback   bool
	writeReads int
	err        error
}

func (h *rollbackPostingHeaders) CurrentHeight(ctx context.Context) (uint32, error) {
	tip, err := h.Store.CurrentHeight(ctx)
	if h.armed {
		h.writeReads++
		// Let the KnownTx update pass before interposing on the final update.
		if h.writeReads == 2 {
			h.rollBack()
		}
	}
	return tip, err
}

func (h *rollbackPostingHeaders) PinRootAtDepth(ctx context.Context, root *chainhash.Hash, height, minimum uint32) func() {
	h.rollBack()
	return h.Store.PinRootAtDepth(ctx, root, height, minimum)
}

func (h *rollbackPostingHeaders) rollBack() {
	if h.armed && !h.rollback {
		h.rollback = true
		h.err = h.Store.Rollback(h.target)
	}
}

func postingDepthHeaders(t *testing.T, root *chainhash.Hash, tip, target uint32) *rollbackPostingHeaders {
	t.Helper()
	store, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	prev, err := store.HashAtHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	var batch []*wire.BlockHeader
	for height := uint32(1); height <= tip; height++ {
		merkle := p2phash.Hash{byte(height)}
		if height == 2 {
			merkle = p2phash.Hash(*root)
		}
		header := wire.NewBlockHeader(1, prev, &merkle, 0x1d00ffff, height)
		header.Timestamp = time.Unix(1231006505+int64(height), 0)
		batch = append(batch, header)
		prev = new(header.BlockHash())
	}
	if err := store.AddHeaders(1, batch); err != nil {
		t.Fatal(err)
	}
	return &rollbackPostingHeaders{Store: store, target: target}
}

func TestNodePostDepthAtFinalWrite(t *testing.T) {
	for _, write := range []string{"competitor", "single-merge"} {
		t.Run(write, func(t *testing.T) {
			f := newNoSendLifecycle(t)
			f.build(t)
			n := &nodePostRegtest{noSendNetwork: f.network}
			mined := f.raw.Clone()
			tip, target := uint32(2), uint32(1)
			if write == "competitor" {
				mined.Outputs[0].Satoshis++
				n.spender = mined.TxID().String()
				tip, target = 7, 6
			}
			h := postingDepthHeaders(t, mined.TxID(), tip, target)
			rawTip, err := h.HeaderAtHeight(tip)
			if err != nil {
				t.Fatal(err)
			}
			var savedTip wire.BlockHeader
			if err := savedTip.Deserialize(bytes.NewReader(rawTip)); err != nil {
				t.Fatal(err)
			}
			p := nodepost.Open(t.TempDir(), 2, nodepost.Dependencies{Headers: h, Proofs: n, Spends: n, Wallet: f.wallet, Broadcaster: n})
			original := submitRegtestAdvert(t, p, f)
			if err := n.broadcast(mined.Bytes()); err != nil {
				t.Fatal(err)
			}
			n.tip = 1
			n.noSendNetwork.mine(t, mined.TxID())
			n.tip = tip
			if err := f.wallet.provider.Database.DB.Callback().Update().Before("anvil:conflict-pin").Register("test:arm-posting-rollback", func(*gorm.DB) {
				h.armed = true
				if write == "single-merge" {
					h.rollBack()
				}
			}); err != nil {
				t.Fatal(err)
			}
			processRegtestAdvert(t, p)
			if h.err != nil || !h.rollback || h.Tip() != target || !p.Pending(nodePostTopic) ||
				f.storedAction(t).Status != wdk.TxStatusNoSend || f.known(t, original).Status != wdk.ProvenTxStatusNoSend {
				t.Fatalf("posting changed wallet state or missed rollback: armed=%t rollback=%t err=%v tip=%d", h.armed, h.rollback, h.err, h.Tip())
			}
			f.requireFunding(t, false, "")
			if err := h.AddHeaders(tip, []*wire.BlockHeader{&savedTip}); err != nil {
				t.Fatal(err)
			}
			processRegtestAdvert(t, p)
			want := wdk.ProvenTxStatusCompleted
			if write == "competitor" {
				want = wdk.ProvenTxStatusDoubleSpend
			}
			if p.Pending(nodePostTopic) || f.known(t, original).Status != want {
				t.Fatalf("restored depth did not settle the advert as %s", want)
			}
			if err := h.Rollback(target); err != nil {
				t.Fatal(err)
			}
		})
	}
}
