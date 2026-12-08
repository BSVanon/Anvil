package wallet

import (
	"context"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	libchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// recordingReorgStore is the real toolbox reorg store, with its calls
// recorded in order: "handle:" and the hashes, or "proven".
type recordingReorgStore struct {
	reorgStore
	mu  sync.Mutex
	log []string
}

func (s *recordingReorgStore) HandleReorg(ctx context.Context, hashes []string) error {
	s.mu.Lock()
	s.log = append(s.log, "handle:"+strings.Join(hashes, ","))
	s.mu.Unlock()
	return s.reorgStore.HandleReorg(ctx, hashes)
}

func (s *recordingReorgStore) ProvenPage(ctx context.Context, from, to uint32, offset, limit int) ([]*entity.KnownTx, error) {
	s.mu.Lock()
	s.log = append(s.log, "proven")
	s.mu.Unlock()
	return s.reorgStore.ProvenPage(ctx, from, to, offset, limit)
}

func (s *recordingReorgStore) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func (s *recordingReorgStore) reset() {
	s.mu.Lock()
	s.log = nil
	s.mu.Unlock()
}

// reorgWallet is a real toolbox wallet whose transaction G the reconciler
// completed with a header-checked proof at gHeight; one header sits above.
type reorgWallet struct {
	nw      *NodeWallet
	ev      *fakeEvidence
	spends  *fakeSpends
	r       *Reconciler
	rs      *recordingReorgStore
	G       string
	gTx     *transaction.Transaction
	gHeight uint32
	gBEEF   []byte
}

// newReorgWallet builds it. With handled false the reconciler has no reorg
// handling, as before this release.
func newReorgWallet(t *testing.T, handled bool) *reorgWallet {
	t.Helper()
	nw, _ := newStorageBroadcastWallet(t)
	w := &reorgWallet{nw: nw, ev: newFakeEvidence(), spends: newFakeSpends()}
	nw.services.setChainEvidence(w.ev)
	w.G = fundStorageWallet(t, nw)
	w.gTx = readKnownTx(t, nw, w.G)
	for _, input := range w.gTx.Inputs {
		w.spends.unspent(reconcileOutpoint(input))
	}
	w.gBEEF, w.gHeight = mineAt(t, nw.services, w.gTx)
	addStatusHeader(t, nw.services, &chainhash.Hash{0x77})
	w.ev.mu.Lock()
	w.ev.beef[w.G] = w.gBEEF
	w.ev.mu.Unlock()
	w.ev.set(w.G, arcMinedAt(w.gHeight), wocNotFound())
	w.r = newReconciler(nw.reconcileStore(), nw.services, w.spends,
		ReconcileConfig{MinAge: time.Nanosecond}, nw.reconcile.lines, nw.logger)
	w.r.pace = 0
	w.rs = &recordingReorgStore{reorgStore: nw.reconcileStore()}
	if handled {
		w.r.reorgStore = w.rs
	}
	w.cycle(t)
	if known := w.known(t); known.Status != wdk.ProvenTxStatusCompleted || known.BlockHash == nil {
		t.Fatalf("G not completed with a proof: %s", known.Status)
	}
	return w
}

// cycle runs one cycle through the loop's own entry point.
func (w *reorgWallet) cycle(t *testing.T) ReconcileSnapshot {
	t.Helper()
	if _, failed := w.r.cycle(context.Background()); failed {
		t.Fatal("the cycle failed")
	}
	return w.r.Snapshot()
}

func (w *reorgWallet) known(t *testing.T) *entity.KnownTx {
	t.Helper()
	return knownRow(t, w.nw, w.G)
}

func knownRow(t *testing.T, nw *NodeWallet, txid string) *entity.KnownTx {
	t.Helper()
	rows, err := nw.provider.KnownTxEntity().Read().TxIDs(txid).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("known tx: %d rows, %v", len(rows), err)
	}
	return rows[0]
}

func walletStatus(t *testing.T, nw *NodeWallet, txid string) wdk.TxStatus {
	t.Helper()
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("wallet tx: %d rows, %v", len(rows), err)
	}
	return rows[0].Status
}

// localHashAt is this node's header hash at height, display hex.
func localHashAt(t *testing.T, svc *AnvilServices, height uint32) string {
	t.Helper()
	hash, err := localHash(svc.headerStore, height)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// reorg makes the header store adopt a heavier branch from G's parent block,
// one header per root, and returns the notice it published.
func (w *reorgWallet) reorg(t *testing.T, roots ...*chainhash.Hash) headers.ReorgNotice {
	t.Helper()
	hs := w.nw.services.headerStore
	notices := make(chan headers.ReorgNotice, 1)
	defer hs.SubscribeReorg(notices)()
	adopted, _, err := hs.ReorgTo(forkHeaders(t, hs, w.gHeight-1, roots...))
	if err != nil || !adopted {
		t.Fatalf("branch not adopted: %v", err)
	}
	select {
	case notice := <-notices:
		return notice
	case <-time.After(5 * time.Second):
		t.Fatal("no reorg notice")
	}
	return headers.ReorgNotice{}
}

// forkHeaders chains one header per root on top of the local header at
// from. A nonce no main-chain header uses makes each hash new.
func forkHeaders(t *testing.T, hs *headers.Store, from uint32, roots ...*chainhash.Hash) []*wire.BlockHeader {
	t.Helper()
	previous, err := hs.HashAtHeight(from)
	if err != nil {
		t.Fatal(err)
	}
	branch := make([]*wire.BlockHeader, 0, len(roots))
	for i, root := range roots {
		height := from + 1 + uint32(i)
		merkleRoot, err := libchainhash.NewHashFromStr(root.String())
		if err != nil {
			t.Fatal(err)
		}
		header := wire.NewBlockHeader(1, previous, merkleRoot, 0x1d00ffff, height+1_000_000)
		header.Timestamp = time.Unix(1231006505+int64(height), 0)
		branch = append(branch, header)
		hash := header.BlockHash()
		previous = &hash
	}
	return branch
}

// pathAt is tx's proof BEEF at height, and the merkle root it computes; no
// header is added.
func pathAt(t *testing.T, tx *transaction.Transaction, height uint32) ([]byte, *chainhash.Hash) {
	t.Helper()
	yes, duplicate := true, true
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	root, err := path.ComputeRoot(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	beef, err := buildBEEFFromTx(tx, hex.EncodeToString(path.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return beef, root
}

// threeRoots is a branch of three headers with no wallet transaction: one
// more than the two it replaces above G's parent.
func threeRoots() []*chainhash.Hash {
	return []*chainhash.Hash{{0x01, 0xab}, {0x02, 0xab}, {0x03, 0xab}}
}
