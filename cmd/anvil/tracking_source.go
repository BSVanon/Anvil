package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// trackSource is the version tracker's view of the node's transaction
// paths: the proof store; the tx-status path and the proof fetch, ARC
// first, then WhatsOnChain (spv.ProofFetcher, as GET /tx/{txid}/status and
// GET /tx/{txid}/beef use them); and the content fetch path for a
// transaction not yet mined (the block cache, a P2P fetch, then
// WhatsOnChain). A transaction counts as mined only with a merkle path the
// node's own headers confirm; what an upstream says about it is never
// enough.
type trackSource struct {
	proofs  proofReader
	fetcher proofFetcher // nil: no tx-status path
	rawTx   func(ctx context.Context, txid string) ([]byte, error)
	headers chaintracker.ChainTracker
	logger  *slog.Logger // nil: slog.Default()
}

// proofReader is the part of spv.ProofStore the tracker uses.
type proofReader interface {
	GetBEEF(txid string) ([]byte, error)
}

// proofFetcher is the part of spv.ProofFetcher the tracker uses.
type proofFetcher interface {
	TxStatus(txid string) (*spv.TxStatusResult, error)
	FetchBEEF(txid string) ([]byte, string, error)
}

// Tx returns txid's transaction, with its merkle path when it is proven
// mined. Callers that need a script-rule height use TransactionWithHeight,
// which also requires a positive status answer for an unmined transaction.
func (s *trackSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	if tx, _, _, err := s.lookup(ctx, txid); err == nil && tx != nil {
		return tx, nil
	}
	raw, err := s.rawTx(ctx, txid)
	if err != nil {
		return nil, err
	}
	return transaction.NewTransactionFromBytes(raw)
}

// TransactionWithHeight performs the verifier's existing transaction-source
// walk once and carries its mined/unmined decision into script verification.
// It does not make a second status or proof request to establish the height.
func (s *trackSource) TransactionWithHeight(ctx context.Context, txid string) (*transaction.Transaction, uint32, error) {
	if s == nil {
		return nil, 0, errors.New("transaction height source is unavailable")
	}
	tx, status, reportedMined, err := s.lookup(ctx, txid)
	if err != nil {
		return nil, 0, err
	}
	if tx != nil {
		height, err := s.TransactionHeight(ctx, txid, tx)
		return tx, height, err
	}
	if reportedMined {
		return nil, 0, errors.New("mined transaction height is not proven by this node")
	}
	if !status.Known || status.Mined {
		return nil, 0, errors.New("unmined transaction status is not known")
	}
	raw, err := s.rawTx(ctx, txid)
	if err != nil {
		return nil, 0, err
	}
	tx, err = transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return nil, 0, err
	}
	return tx, spendwatch.UnminedTransactionHeight, nil
}

// TransactionHeight establishes the script-rule height for a transaction the
// spend verifier fetched. A merkle path counts only after this node's chain
// tracker verifies it. Unmined height comes from TransactionWithHeight, which
// retains the status decision made by the fetch rather than asking again.
func (s *trackSource) TransactionHeight(ctx context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	if s == nil || s.headers == nil || tx == nil || tx.TxID().String() != txid {
		return 0, errors.New("transaction height is unavailable")
	}
	if tx.MerklePath != nil {
		ok, err := tx.MerklePath.Verify(ctx, tx.TxID(), s.headers)
		if err != nil || !ok {
			return 0, errors.New("transaction merkle path is not proven by this node")
		}
		return tx.MerklePath.BlockHeight, nil
	}
	return 0, errors.New("unmined transaction height metadata is unavailable")
}

// Status returns txid's chain status. Mined means proven mined.
func (s *trackSource) Status(ctx context.Context, txid string) (ordtrack.Status, error) {
	_, st, _, err := s.lookup(ctx, txid)
	return st, err
}

// lookup returns txid proven mined, from the proof store or from a proof
// fetched once the tx-status path reports it mined; or, when it cannot be
// proven mined, a nil transaction and what the tx-status path knows. Only
// a tx-status path that cannot answer is an error.
func (s *trackSource) lookup(ctx context.Context, txid string) (*transaction.Transaction, ordtrack.Status, bool, error) {
	if beef, err := s.proofs.GetBEEF(txid); err == nil {
		if tx := s.proven(ctx, beef, txid); tx != nil {
			return tx, minedStatus(tx), true, nil
		}
	}
	if s.fetcher == nil {
		return nil, ordtrack.Status{}, false, nil
	}
	st, err := s.txStatus(ctx, txid)
	if err != nil {
		return nil, ordtrack.Status{}, false, fmt.Errorf("tx status: %w", err)
	}
	if st == nil || !st.Found {
		return nil, ordtrack.Status{}, false, nil
	}
	knownUnmined := statusKnownUnmined(st)
	if !st.Mined {
		return nil, ordtrack.Status{Known: knownUnmined}, !knownUnmined, nil
	}
	beef, err := s.fetchBEEF(ctx, txid)
	if err != nil {
		return nil, ordtrack.Status{Known: true}, true, nil
	}
	tx := s.proven(ctx, beef, txid)
	if tx == nil {
		return nil, ordtrack.Status{Known: true}, true, nil
	}
	return tx, minedStatus(tx), true, nil
}

func statusKnownUnmined(st *spv.TxStatusResult) bool {
	if st == nil || !st.Found || st.Mined || st.BlockHeight != 0 || st.BlockEvidence {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(st.Status)) {
	case "QUEUED", "RECEIVED", "STORED", "ANNOUNCED_TO_NETWORK",
		"REQUESTED_BY_NETWORK", "SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK",
		"SEEN_IN_ORPHAN_MEMPOOL", "SEEN_ON_NETWORK", "DOUBLE_SPEND_ATTEMPTED":
		return true
	default:
		return false
	}
}

// txStatus asks the tx-status path under ctx when the fetcher takes one
// (spv.ProofFetcher does), so a tracker that is stopping does not wait out
// a broadcaster walk.
func (s *trackSource) txStatus(ctx context.Context, txid string) (*spv.TxStatusResult, error) {
	if f, ok := s.fetcher.(interface {
		TxStatusContext(context.Context, string) (*spv.TxStatusResult, error)
	}); ok {
		return f.TxStatusContext(ctx, txid)
	}
	return s.fetcher.TxStatus(txid)
}

// fetchBEEF is the fetcher's FetchBEEF behind a panic recover. A panic
// inside it, such as an upstream reply reaching code that does not expect
// it, becomes this one txid's error, logged with its stack, so the loop
// calling lookup (the version tracker's, or a certificate spend check)
// keeps running and the txid is checked again later, like any other failed
// fetch.
//
// For a log-quiet ctx (internal/logquiet: a wallet reconcile check) the
// fetcher's quiet fetch is used when it has one: the same fetch, with no
// deadline taken from ctx, whose success line is not logged at info. The
// panic report names no txid.
func (s *trackSource) fetchBEEF(ctx context.Context, txid string) (beef []byte, err error) {
	quiet := logquiet.Quiet(ctx)
	defer func() {
		if p := recover(); p != nil {
			logger := s.logger
			if logger == nil {
				logger = slog.Default()
			}
			if quiet {
				// The panic value can carry a txid: only its type is named.
				logger.Error("fetching a transaction's proof panicked; treating it as not yet proven",
					"panic_type", fmt.Sprintf("%T", p), "stack", logaddr.PanicStack(string(debug.Stack())))
				beef, err = nil, fmt.Errorf("fetch BEEF panicked: %T", p)
				return
			}
			logger.Error("fetching a transaction's proof panicked; treating it as not yet proven",
				"panic_type", fmt.Sprintf("%T", p), "stack", logaddr.PanicStack(string(debug.Stack())))
			beef, err = nil, fmt.Errorf("fetch BEEF panicked: %T", p)
		}
	}()
	if quiet {
		if f, ok := s.fetcher.(interface {
			FetchBEEFQuiet(context.Context, string) ([]byte, string, error)
		}); ok {
			// Detached keeps only the quiet mark. Preserve the caller's
			// requester, if any, without inheriting its deadline.
			requester, marked := provenance.RequesterFrom(ctx)
			proofCtx := logquiet.Detached(ctx)
			if marked {
				proofCtx = provenance.WithRequester(proofCtx, requester)
			}
			beef, _, err = f.FetchBEEFQuiet(proofCtx, txid)
			return beef, err
		}
	}
	beef, _, err = s.fetcher.FetchBEEF(txid)
	return beef, err
}

// proven returns beef's subject when it is txid with a merkle path that
// the node's headers confirm, else nil.
func (s *trackSource) proven(ctx context.Context, beef []byte, txid string) *transaction.Transaction {
	tx, err := beefSubject(beef)
	if err != nil || tx.MerklePath == nil || tx.TxID().String() != txid || s.headers == nil {
		return nil
	}
	ok, err := tx.MerklePath.Verify(ctx, tx.TxID(), s.headers)
	if err != nil || !ok {
		return nil
	}
	return tx
}

func minedStatus(tx *transaction.Transaction) ordtrack.Status {
	return ordtrack.Status{Known: true, Mined: true, Height: tx.MerklePath.BlockHeight}
}

// beefSubject is transaction.NewTransactionFromBEEF behind a panic recover.
func beefSubject(beef []byte) (tx *transaction.Transaction, err error) {
	defer func() {
		if p := recover(); p != nil {
			tx, err = nil, fmt.Errorf("BEEF parse panicked: %v", p)
		}
	}()
	tx, err = transaction.NewTransactionFromBEEF(beef)
	if err == nil && tx == nil {
		err = errors.New("BEEF has no subject")
	}
	return tx, err
}
