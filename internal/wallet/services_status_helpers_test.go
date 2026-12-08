package wallet

import (
	"context"
	"encoding/hex"
	"errors"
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

// fakeEvidence stands in for the node's probe sources and proof fetcher. A
// txid it has no answers for is positively not found by ARC and WoC both.
type fakeEvidence struct {
	mu         sync.Mutex
	answers    map[string][]spv.TxSourceAnswer
	beef       map[string][]byte
	fetchErr   error
	probePanic bool
	fetchPanic bool
	probes     int
	fetches    int
}

func newFakeEvidence() *fakeEvidence {
	return &fakeEvidence{answers: map[string][]spv.TxSourceAnswer{}, beef: map[string][]byte{}}
}

func (f *fakeEvidence) set(txid string, answers ...spv.TxSourceAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[txid] = answers
}

func (f *fakeEvidence) ProbeTxSources(_ context.Context, txid string) []spv.TxSourceAnswer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if f.probePanic {
		panic("probe exploded")
	}
	if answers, ok := f.answers[txid]; ok {
		return answers
	}
	return []spv.TxSourceAnswer{arcNotFound(), wocNotFound()}
}

func (f *fakeEvidence) FetchBEEFQuiet(_ context.Context, txid string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	if f.fetchPanic {
		panic("fetch exploded")
	}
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

func arcNotFound() spv.TxSourceAnswer { return spv.TxSourceAnswer{Source: spv.BEEFSourceARC} }
func wocNotFound() spv.TxSourceAnswer { return spv.TxSourceAnswer{Source: spv.BEEFSourceWoC} }

func arcSaid(status string) spv.TxSourceAnswer {
	return spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Found: true, Status: status}
}

func arcMinedAt(height uint32) spv.TxSourceAnswer {
	return spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Found: true, Status: "MINED", Mined: true, BlockHeight: height, BlockEvidence: true}
}

func wocSaw() spv.TxSourceAnswer {
	return spv.TxSourceAnswer{Source: spv.BEEFSourceWoC, Found: true, Status: "SEEN_ON_NETWORK"}
}

func sourceFault(source, detail string) spv.TxSourceAnswer {
	return spv.TxSourceAnswer{Source: source, Err: errors.New(detail)}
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
	fx := provenFixture(t, svc, 1, svc.headerStore.Tip()+1)
	root, err := fx.path.ComputeRoot(fx.tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if forged {
		root = &chainhash.Hash{0x01}
	}
	addStatusHeader(t, svc, root)
	return fx
}

// provenFixture is a transaction with a two-leaf merkle path at height; no
// header is added for it.
func provenFixture(t *testing.T, svc *AnvilServices, sats uint64, height uint32) *minedFixture {
	t.Helper()
	tx := statusTestTx(t, sats)
	yes, duplicate := true, true
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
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

func requireStatusError(t *testing.T, svc *AnvilServices, txid string) error {
	t.Helper()
	result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid})
	if err == nil || result != nil {
		t.Fatalf("status = %+v, %v; want an error and no result", result, err)
	}
	return err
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
	// The echoed TxID is always the normalised (lowercase) key, whatever the
	// caller's case and whatever TxID an override's detail carried.
	if key := strings.ToLower(txid); detail.TxID != key {
		t.Fatalf("echoed TxID %q, want the normalised key %q", detail.TxID, key)
	}
	if detail.Status != want {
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
