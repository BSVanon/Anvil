package wallet

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	libchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// staleBlockAnswer is an ARC record naming a block that is not a sighting.
func staleBlockAnswer(height uint32) spv.TxSourceAnswer {
	return spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Found: true,
		Status: "MINED_IN_STALE_BLOCK", BlockHeight: height, BlockEvidence: true}
}

// R8: a stored proof above the local header tip is a MerklePath error, even
// when the network sees the tx, and no probe runs past it. Its status is the
// bad-stored-proof answer, "known" with no depth, never the probe's answer.
func TestStoredProofAboveTipIsAnError(t *testing.T) {
	svc := tmpServices(t)
	fx := provenFixture(t, svc, 10, svc.headerStore.Tip()+1)
	storeStatusBEEF(t, svc, fx.beef)
	evidence := newFakeEvidence()
	evidence.set(fx.txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	svc.setChainEvidence(evidence)
	requireBadProofAnswer(t, svc, fx.txid)
	_, err := svc.MerklePath(context.Background(), fx.txid)
	requireNotNotFound(t, err)
	if !errors.Is(err, errHeadersBehind) {
		t.Fatalf("merkle path error %v, want headers behind", err)
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times past a stored proof", probes)
	}
}

// R2: a fetched proof above the local tip cannot be checked yet. With a
// sighting the tx is "known" at depth 0; without one the call is an error.
// MerklePath is an error either way.
func TestFetchedProofAboveTip(t *testing.T) {
	t.Run("with a sighting", func(t *testing.T) {
		svc := tmpServices(t)
		var logs bytes.Buffer
		svc.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		height := svc.headerStore.Tip() + 1
		fx := provenFixture(t, svc, 11, height)
		evidence := newFakeEvidence()
		evidence.set(fx.txid, arcMinedAt(height), wocNotFound())
		evidence.beef[fx.txid] = fx.beef
		svc.setChainEvidence(evidence)
		requireStatusDetail(t, svc, fx.txid, "known", intPtr(0))
		_, err := svc.MerklePath(context.Background(), fx.txid)
		requireNotNotFound(t, err)
		if !errors.Is(err, errHeadersBehind) {
			t.Fatalf("merkle path error %v, want headers behind", err)
		}
		if _, fetches := evidence.counts(); fetches == 0 {
			t.Fatal("the proof was never fetched")
		}
		// R7: the wallet's own log line names no txid.
		if !strings.Contains(logs.String(), "without a checkable proof") || strings.Contains(logs.String(), fx.txid) {
			t.Fatalf("unexpected wallet log: %s", logs.String())
		}
	})
	t.Run("without a sighting", func(t *testing.T) {
		svc := tmpServices(t)
		height := svc.headerStore.Tip() + 1
		fx := provenFixture(t, svc, 12, height)
		evidence := newFakeEvidence()
		evidence.set(fx.txid, staleBlockAnswer(height), wocNotFound())
		evidence.beef[fx.txid] = fx.beef
		svc.setChainEvidence(evidence)
		if err := requireStatusError(t, svc, fx.txid); !errors.Is(err, errStatusUnsettled) {
			t.Fatalf("status error %v, want unsettled", err)
		}
	})
}

// A stored BEEF whose subject has no merkle path (an unmined tx) is not a
// proof: the answer comes from the probe.
func TestStoredUnminedBEEFFallsThroughToProbe(t *testing.T) {
	svc := tmpServices(t)
	tx := statusTestTx(t, 13)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomicBEEF, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	storeStatusBEEF(t, svc, atomicBEEF)
	txid := tx.TxID().String()
	evidence := newFakeEvidence()
	evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	svc.setChainEvidence(evidence)
	requireStatusDetail(t, svc, txid, "known", intPtr(0))
	if _, err := svc.MerklePath(context.Background(), txid); !errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("merkle path error %v, want not-found for an unmined tx", err)
	}
	if probes, _ := evidence.counts(); probes != 2 {
		t.Fatalf("probes=%d, want 2", probes)
	}
}

// lyingHeaders wraps the header store and can fail or alter its answers.
type lyingHeaders struct {
	proofHeaders
	header    []byte
	headerErr error
	rootErr   error
	invalid   bool
}

func (l lyingHeaders) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	if l.rootErr != nil {
		return false, l.rootErr
	}
	if l.invalid {
		return false, nil
	}
	return l.proofHeaders.IsValidRootForHeight(ctx, root, height)
}

func (l lyingHeaders) HeaderAtHeight(height uint32) ([]byte, error) {
	if l.headerErr != nil {
		return nil, l.headerErr
	}
	if l.header != nil {
		return l.header, nil
	}
	return l.proofHeaders.HeaderAtHeight(height)
}

// verifiedPath reads the header back after the root check and refuses a
// header that no longer carries the root; header faults are errors whose
// text hides the cause.
func TestVerifiedPathHeaderReadBack(t *testing.T) {
	fx := newMinedFixture(t, false)
	ctx, hash := context.Background(), fx.tx.TxID()
	base := proofHeaders(fx.svc.headerStore)
	if _, err := verifiedPath(ctx, base, hash, fx.path); err != nil {
		t.Fatalf("a good proof failed: %v", err)
	}
	var other bytes.Buffer
	if err := wire.NewBlockHeader(1, &libchainhash.Hash{}, &libchainhash.Hash{0x09}, 0x1d00ffff, 1).Serialize(&other); err != nil {
		t.Fatal(err)
	}
	_, err := verifiedPath(ctx, lyingHeaders{proofHeaders: base, header: other.Bytes()}, hash, fx.path)
	if !errors.Is(err, errProofRefused) || !strings.Contains(err.Error(), "changed while it was read") {
		t.Fatalf("a changed header: %v, want a refusal", err)
	}
	_, err = verifiedPath(ctx, lyingHeaders{proofHeaders: base, invalid: true}, hash, fx.path)
	if !errors.Is(err, errProofRefused) || !strings.Contains(err.Error(), "not the local header root") {
		t.Fatalf("an invalid root: %v, want a refusal", err)
	}
	if _, err := verifiedPath(ctx, lyingHeaders{proofHeaders: base, header: []byte{1, 2, 3}}, hash, fx.path); err == nil {
		t.Fatal("an unreadable header was accepted")
	}
	faults := map[string]lyingHeaders{
		"header read": {proofHeaders: base, headerErr: errors.New("leveldb: /data/headers corrupted")},
		"root check":  {proofHeaders: base, rootErr: errors.New("leveldb: /data/headers corrupted")},
	}
	for name, hdrs := range faults {
		cause := hdrs.headerErr
		if cause == nil {
			cause = hdrs.rootErr
		}
		_, err := verifiedPath(ctx, hdrs, hash, fx.path)
		if !errors.Is(err, cause) || strings.Contains(err.Error(), "/data/headers") {
			t.Fatalf("%s fault: %v, want the cause wrapped and hidden", name, err)
		}
	}
}

// A panic while a proof is read, checked or fetched is a refusal, never a
// crash and never "known".
func TestProofPanicIsRefused(t *testing.T) {
	recovered := func() (err error) {
		defer recoveredProof(&err)
		panic("boom")
	}()
	if !errors.Is(recovered, errProofRefused) {
		t.Fatalf("recovered panic %v, want a refusal", recovered)
	}

	fx := newMinedFixture(t, false)
	yes := true
	broken := transaction.NewMerklePath(1, [][]*transaction.PathElement{{
		{Offset: 0, Hash: fx.tx.TxID(), Txid: &yes}, {Offset: 1}, // a sibling with no hash
	}})
	_, err := verifiedPath(context.Background(), fx.svc.headerStore, fx.tx.TxID(), broken)
	if !errors.Is(err, errProofRefused) || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("a path that panics: %v, want a recovered refusal", err)
	}

	evidence := newFakeEvidence()
	evidence.set(fx.txid, arcMinedAt(1), wocNotFound())
	evidence.fetchPanic = true
	fx.svc.setChainEvidence(evidence)
	if err := requireStatusError(t, fx.svc, fx.txid); !errors.Is(err, errProofRefused) {
		t.Fatalf("status error %v, want a refusal", err)
	}
	if _, err := fx.svc.MerklePath(context.Background(), fx.txid); !errors.Is(err, errProofRefused) {
		t.Fatalf("merkle path error %v, want a refusal", err)
	}
}

// A BEEF that cannot be parsed is refused, never a panic.
func TestSubjectFromUnreadableBEEF(t *testing.T) {
	hash := statusTestTx(t, 14).TxID()
	for _, beef := range [][]byte{nil, {0xde, 0xad, 0xbe, 0xef}, bytes.Repeat([]byte{0xff}, 64)} {
		if _, err := subjectFromBEEF(beef, hash); !errors.Is(err, errProofRefused) {
			t.Fatalf("subjectFromBEEF(%x) = %v, want a refusal", beef, err)
		}
	}
}

// R7: no error from either method repeats the txid, even when a source's
// fault or the proof fetcher's error carries it.
func TestStatusErrorsNameNoTxID(t *testing.T) {
	requireNoTxID := func(t *testing.T, err error, txid string) {
		t.Helper()
		if err == nil || strings.Contains(strings.ToLower(err.Error()), txid) {
			t.Fatalf("error %v: want an error without the txid", err)
		}
	}
	t.Run("source fault", func(t *testing.T) {
		svc := tmpServices(t)
		txid := statusTestTx(t, 15).TxID().String()
		evidence := newFakeEvidence()
		evidence.set(txid, sourceFault(spv.BEEFSourceARC, "ARC returned 500 for "+txid), wocNotFound())
		svc.setChainEvidence(evidence)
		requireNoTxID(t, requireStatusError(t, svc, txid), txid)
		_, err := svc.MerklePath(context.Background(), txid)
		requireNoTxID(t, err, txid)
	})
	t.Run("unsettled", func(t *testing.T) {
		svc := tmpServices(t)
		txid := statusTestTx(t, 16).TxID().String()
		evidence := newFakeEvidence()
		evidence.set(txid, arcSaid("QUEUED"), wocNotFound())
		svc.setChainEvidence(evidence)
		requireNoTxID(t, requireStatusError(t, svc, txid), txid)
	})
	t.Run("proof fetch failure", func(t *testing.T) {
		svc := tmpServices(t)
		txid := statusTestTx(t, 17).TxID().String()
		fetchErr := errors.New("GET https://example.invalid/tx/" + txid + "/proof: 502")
		evidence := newFakeEvidence()
		evidence.set(txid, arcMinedAt(1), wocNotFound())
		evidence.fetchErr = fetchErr
		svc.setChainEvidence(evidence)
		_, err := svc.MerklePath(context.Background(), txid)
		requireNoTxID(t, err, txid)
		if !errors.Is(err, errProofUnavailable) || !errors.Is(err, fetchErr) {
			t.Fatalf("merkle path error %v, want the fetch failure wrapped", err)
		}
	})
	t.Run("forged proof", func(t *testing.T) {
		fx := newMinedFixture(t, true)
		evidence := newFakeEvidence()
		evidence.set(fx.txid, arcMinedAt(1), wocNotFound())
		evidence.beef[fx.txid] = fx.beef
		fx.svc.setChainEvidence(evidence)
		requireNoTxID(t, requireStatusError(t, fx.svc, fx.txid), fx.txid)
		_, err := fx.svc.MerklePath(context.Background(), fx.txid)
		requireNoTxID(t, err, fx.txid)
		storeStatusBEEF(t, fx.svc, fx.beef)
		_, err = fx.svc.MerklePath(context.Background(), fx.txid)
		requireNoTxID(t, err, fx.txid)
		// R8: a stored proof that fails the check is no status error at all.
		requireBadProofAnswer(t, fx.svc, fx.txid)
	})
	t.Run("headers behind", func(t *testing.T) {
		svc := tmpServices(t)
		fx := provenFixture(t, svc, 18, svc.headerStore.Tip()+1)
		storeStatusBEEF(t, svc, fx.beef)
		_, err := svc.MerklePath(context.Background(), fx.txid)
		requireNoTxID(t, err, fx.txid)
		requireBadProofAnswer(t, svc, fx.txid) // R8
	})
}
