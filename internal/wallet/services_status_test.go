package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	libchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// fakeEvidence stands in for the node's upstream status probe and proof
// fetcher. A txid it has no answer for is positively not found.
type fakeEvidence struct {
	mu       sync.Mutex
	status   map[string]*spv.TxStatusResult
	errs     map[string]error
	beef     map[string][]byte
	fetchErr error
	probes   int
	fetches  int
}

func newFakeEvidence() *fakeEvidence {
	return &fakeEvidence{status: map[string]*spv.TxStatusResult{}, errs: map[string]error{}, beef: map[string][]byte{}}
}

func (f *fakeEvidence) TxStatusContext(_ context.Context, txid string) (*spv.TxStatusResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if err := f.errs[txid]; err != nil {
		return nil, err
	}
	if seen, ok := f.status[txid]; ok {
		return seen, nil
	}
	return &spv.TxStatusResult{Found: false}, nil
}

func (f *fakeEvidence) FetchBEEF(txid string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	if f.fetchErr != nil {
		return nil, "", f.fetchErr
	}
	if beef, ok := f.beef[txid]; ok {
		return beef, "fake", nil
	}
	return nil, "", errors.New("no confirmed proof")
}

func (f *fakeEvidence) counts() (probes, fetches int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probes, f.fetches
}

// minedFixture is a one-output transaction proven in a block at height 1 of
// the services' header store.
type minedFixture struct {
	svc  *AnvilServices
	tx   *transaction.Transaction
	txid string
	path *transaction.MerklePath
	beef []byte
}

// newMinedFixture mines a transaction at height 1. With forged set, the local
// header at height 1 carries a different merkle root than the proof computes.
func newMinedFixture(t *testing.T, forged bool) *minedFixture {
	t.Helper()
	svc := tmpServices(t)
	tx := statusTestTx(t, 1)
	yes, duplicate := true, true
	path := transaction.NewMerklePath(svc.headerStore.Tip()+1, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	root, err := path.ComputeRoot(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if forged {
		root = &chainhash.Hash{0x01}
	}
	addStatusHeader(t, svc, root)
	beef, err := buildBEEFFromTx(tx, hex.EncodeToString(path.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return &minedFixture{svc: svc, tx: tx, txid: tx.TxID().String(), path: path, beef: beef}
}

func statusTestTx(t *testing.T, sats uint64) *transaction.Transaction {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.Version = 1
	lock, err := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	if err != nil {
		t.Fatal(err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: lock})
	return tx
}

// addStatusHeader appends a header whose merkle root is root.
func addStatusHeader(t *testing.T, svc *AnvilServices, root *chainhash.Hash) uint32 {
	t.Helper()
	height := svc.headerStore.Tip() + 1
	previous, err := svc.headerStore.HashAtHeight(height - 1)
	if err != nil {
		t.Fatal(err)
	}
	merkleRoot, err := libchainhash.NewHashFromStr(root.String())
	if err != nil {
		t.Fatal(err)
	}
	header := wire.NewBlockHeader(1, previous, merkleRoot, 0x1d00ffff, height)
	header.Timestamp = time.Unix(1231006505+int64(height), 0)
	if err := svc.headerStore.AddHeaders(height, []*wire.BlockHeader{header}); err != nil {
		t.Fatal(err)
	}
	return height
}

func storeStatusBEEF(t *testing.T, svc *AnvilServices, beef []byte) {
	t.Helper()
	if _, err := svc.proofStore.StoreBEEF(beef); err != nil {
		t.Fatal(err)
	}
}

func requireNotNotFound(t *testing.T, err error) {
	t.Helper()
	if err == nil || errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("expected an error that is not not-found, got %v", err)
	}
}

func requireStatusDetail(t *testing.T, svc *AnvilServices, txid, want string, wantDepth *int) {
	t.Helper()
	result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != wdk.GetStatusSuccess || result.Name != "anvil" || len(result.Results) != 1 {
		t.Fatalf("unexpected status result %+v", result)
	}
	detail := result.Results[0]
	if detail.TxID != txid || detail.Status != want {
		t.Fatalf("status detail %+v, want %s", detail, want)
	}
	switch {
	case wantDepth == nil && detail.Depth != nil:
		t.Fatalf("depth=%d, want none", *detail.Depth)
	case wantDepth != nil && (detail.Depth == nil || *detail.Depth != *wantDepth):
		t.Fatalf("depth=%v, want %d", detail.Depth, *wantDepth)
	}
}

func intPtr(v int) *int { return &v }

// T-0.1: a proof this node holds is returned with the block named from local
// headers, without asking upstream.
func TestMerklePathVerifiedLocalProof(t *testing.T) {
	fx := newMinedFixture(t, false)
	storeStatusBEEF(t, fx.svc, fx.beef)
	result, err := fx.svc.MerklePath(context.Background(), strings.ToUpper(fx.txid))
	if err != nil {
		t.Fatal(err)
	}
	header, err := fx.svc.ChainHeaderByHeight(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if result.MerklePath == nil || result.BlockHeader == nil {
		t.Fatalf("missing proof or header: %+v", result)
	}
	if got := result.BlockHeader; got.Height != 1 || got.Hash != header.Hash || got.MerkleRoot != header.MerkleRoot {
		t.Fatalf("block header %+v, want height 1 hash %s root %s", got, header.Hash, header.MerkleRoot)
	}
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(1))
}

// T-0.2: a proof whose root is not the local header's root is refused as an
// error, never as not-found, whether it is held locally or fetched.
func TestMerklePathRefusesForgedRoot(t *testing.T) {
	t.Run("local proof, no upstream", func(t *testing.T) {
		fx := newMinedFixture(t, true)
		storeStatusBEEF(t, fx.svc, fx.beef)
		_, err := fx.svc.MerklePath(context.Background(), fx.txid)
		requireNotNotFound(t, err)
		// With the network seeing it unmined, the forged local proof still
		// does not make it "mined".
		evidence := newFakeEvidence()
		evidence.status[fx.txid] = &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}
		fx.svc.setChainEvidence(evidence)
		requireStatusDetail(t, fx.svc, fx.txid, "known", intPtr(0))
	})
	t.Run("fetched proof", func(t *testing.T) {
		fx := newMinedFixture(t, true)
		evidence := newFakeEvidence()
		evidence.status[fx.txid] = &spv.TxStatusResult{Found: true, Mined: true, BlockHeight: 1, BlockEvidence: true, Status: "MINED"}
		evidence.beef[fx.txid] = fx.beef
		fx.svc.setChainEvidence(evidence)
		_, err := fx.svc.MerklePath(context.Background(), fx.txid)
		requireNotNotFound(t, err)
		if !strings.Contains(err.Error(), "not the local header root") {
			t.Fatalf("refused for the wrong reason: %v", err)
		}
		if _, fetches := evidence.counts(); fetches == 0 {
			t.Fatal("the forged proof was never fetched")
		}
		requireStatusDetail(t, fx.svc, fx.txid, "known", intPtr(0))
	})
}

// T-0.2: a path that does not hold the txid, or a BEEF for another
// transaction, proves nothing.
func TestMerklePathRefusesProofOfAnotherTx(t *testing.T) {
	fx := newMinedFixture(t, false)
	other := statusTestTx(t, 2)
	if _, err := fx.svc.verifiedPath(context.Background(), other.TxID(), fx.path); err == nil {
		t.Fatal("a path without the txid was accepted")
	}
	evidence := newFakeEvidence()
	evidence.status[other.TxID().String()] = &spv.TxStatusResult{Found: true, Mined: true, BlockHeight: 1, Status: "MINED"}
	evidence.beef[other.TxID().String()] = fx.beef
	fx.svc.setChainEvidence(evidence)
	_, err := fx.svc.MerklePath(context.Background(), other.TxID().String())
	requireNotNotFound(t, err)
}

// T-0.3: a provider fault, an empty answer, or no evidence source is an
// error from both methods, never not-found or "unknown".
func TestStatusFaultIsNeverNotFound(t *testing.T) {
	txid := statusTestTx(t, 3).TxID().String()
	cases := map[string]func(*AnvilServices){
		"no evidence source": func(*AnvilServices) {},
		"provider fault": func(svc *AnvilServices) {
			evidence := newFakeEvidence()
			evidence.errs[txid] = errors.New("upstream returned 503")
			svc.setChainEvidence(evidence)
		},
		"empty answer": func(svc *AnvilServices) {
			evidence := newFakeEvidence()
			evidence.status[txid] = nil
			svc.setChainEvidence(evidence)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			svc := tmpServices(t)
			setup(svc)
			_, err := svc.MerklePath(context.Background(), txid)
			requireNotNotFound(t, err)
			if result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid}); err == nil {
				t.Fatalf("expected an error, got %+v", result)
			}
		})
	}
}

// T-0.3: one txid's fault fails the whole call; no partial answer leaks.
func TestStatusOneFaultFailsWholeCall(t *testing.T) {
	svc := tmpServices(t)
	seen, faulted := statusTestTx(t, 4).TxID().String(), statusTestTx(t, 5).TxID().String()
	evidence := newFakeEvidence()
	evidence.status[seen] = &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}
	evidence.errs[faulted] = errors.New("upstream timed out")
	svc.setChainEvidence(evidence)
	if result, err := svc.GetStatusForTxIDs(context.Background(), []string{seen, faulted}); err == nil || result != nil {
		t.Fatalf("expected an error and no result, got %+v, %v", result, err)
	}
}

// T-0.5: a positive not-found yields wdk.ErrNotFoundError and "unknown".
func TestStatusPositiveNotFound(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 6).TxID().String()
	svc.setChainEvidence(newFakeEvidence())
	if _, err := svc.MerklePath(context.Background(), txid); !errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("expected not-found, got %v", err)
	}
	requireStatusDetail(t, svc, txid, "unknown", nil)
}

// A tx the network sees unmined is "known" at depth 0, and positively has no
// proof yet; no proof fetch is spent on it.
func TestStatusKnownUnmined(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 7).TxID().String()
	evidence := newFakeEvidence()
	evidence.status[txid] = &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}
	svc.setChainEvidence(evidence)
	requireStatusDetail(t, svc, txid, "known", intPtr(0))
	if _, err := svc.MerklePath(context.Background(), txid); !errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("expected not-found for an unmined tx, got %v", err)
	}
	if _, fetches := evidence.counts(); fetches != 0 {
		t.Fatalf("fetched a proof %d times for an unmined tx", fetches)
	}
}

// T-0.6: a fetched proof that checks is "mined" with its depth from the
// local tip, held locally or not.
func TestStatusMinedDepth(t *testing.T) {
	fx := newMinedFixture(t, false)
	addStatusHeader(t, fx.svc, &chainhash.Hash{0x02})
	addStatusHeader(t, fx.svc, &chainhash.Hash{0x03})
	evidence := newFakeEvidence()
	evidence.status[fx.txid] = &spv.TxStatusResult{Found: true, Mined: true, BlockHeight: 1, BlockEvidence: true, Status: "MINED"}
	evidence.beef[fx.txid] = fx.beef
	fx.svc.setChainEvidence(evidence)
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(3))
	result, err := fx.svc.MerklePath(context.Background(), fx.txid)
	if err != nil || result.BlockHeader == nil || result.BlockHeader.Height != 1 {
		t.Fatalf("fetched proof result %+v, error %v", result, err)
	}

	storeStatusBEEF(t, fx.svc, fx.beef)
	fx.svc.setChainEvidence(nil)
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(3))
}

// A mined answer without a proof that can be fetched is only "known", and
// MerklePath is an error, not not-found.
func TestStatusMinedWithoutProofIsKnown(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 8).TxID().String()
	evidence := newFakeEvidence()
	evidence.status[txid] = &spv.TxStatusResult{Found: true, Mined: true, BlockHeight: 1, BlockEvidence: true, Status: "MINED"}
	evidence.fetchErr = errors.New("proof source unreachable")
	svc.setChainEvidence(evidence)
	requireStatusDetail(t, svc, txid, "known", intPtr(0))
	_, err := svc.MerklePath(context.Background(), txid)
	requireNotNotFound(t, err)
}

// T-0.7: more txids than the limit are refused before any upstream probe.
func TestStatusTxIDLimit(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	txids := make([]string, walletStatusTxIDLimit+1)
	for i := range txids {
		txids[i] = fmt.Sprintf("%064x", i+1)
	}
	if result, err := svc.GetStatusForTxIDs(context.Background(), txids); err == nil {
		t.Fatalf("expected the limit to refuse %d txids, got %+v", len(txids), result)
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times for a refused call", probes)
	}
	result, err := svc.GetStatusForTxIDs(context.Background(), txids[:walletStatusTxIDLimit])
	if err != nil || len(result.Results) != walletStatusTxIDLimit {
		t.Fatalf("a call at the limit failed: %+v, %v", result, err)
	}
}

func TestStatusMalformedTxID(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	for _, txid := range []string{"abc123", strings.Repeat("zz", 32), strings.Repeat("a", 66)} {
		if _, err := svc.MerklePath(context.Background(), txid); err == nil || errors.Is(err, wdk.ErrNotFoundError) {
			t.Fatalf("MerklePath(%q) error=%v, want a malformed-txid error", txid, err)
		}
		if result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid}); err == nil {
			t.Fatalf("GetStatusForTxIDs(%q) = %+v, want an error", txid, result)
		}
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times for malformed txids", probes)
	}
}
