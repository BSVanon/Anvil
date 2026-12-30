package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/libsv/go-p2p/wire"
)

// AnvilServices implements wdk.Services, bridging go-wallet-toolbox to
// Anvil's header store, proof store, and broadcast infrastructure.
type AnvilServices struct {
	headerStore *headers.Store
	proofStore  *spv.ProofStore
	broadcaster *txrelay.Broadcaster
	logger      *slog.Logger
	broadcasts  *walletBroadcastCoordinator
	// Node-backed services enable the lookup before storage starts, then
	// publish the provider once it can answer. Standalone services have no store.
	walletStore *atomic.Pointer[storage.Provider]
	// evidence is the upstream status probe and proof fetcher behind
	// MerklePath and GetStatusForTxIDs (services_status.go). It is set after
	// construction, while background tasks already run.
	evidence atomic.Pointer[chainEvidenceSlot]
	// statusOverride answers GetStatusForTxIDs before any probe when set
	// (services_override.go).
	statusOverride atomic.Pointer[statusOverrideSlot]
	// badProofs counts the stored proofs read that could not be used: each
	// read of one that does not check against local headers, names another
	// transaction, or cannot be read (services_status_proof.go).
	badProofs atomic.Uint64
}

const (
	walletBroadcastDeadline    = 30 * time.Second
	walletBroadcastAnswerLimit = 300
)

// NewAnvilServices creates a Services adapter for go-wallet-toolbox.
func NewAnvilServices(
	headerStore *headers.Store,
	proofStore *spv.ProofStore,
	broadcaster *txrelay.Broadcaster,
	loggers ...*slog.Logger,
) *AnvilServices {
	logger := slog.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	return &AnvilServices{
		headerStore: headerStore,
		proofStore:  proofStore,
		broadcaster: broadcaster,
		logger:      logger,
		broadcasts:  newWalletBroadcastCoordinator(),
	}
}

// --- chaintracker.ChainTracker ---

func (s *AnvilServices) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	return s.headerStore.IsValidRootForHeight(ctx, root, height)
}

// ActivationHeights reports the header store's network's script activation
// heights (spv.ActivationHeightsProvider).
func (s *AnvilServices) ActivationHeights() scriptflag.ActivationHeights {
	if s.headerStore == nil {
		return chainnet.Active().ScriptHeights
	}
	return s.headerStore.ActivationHeights()
}

func (s *AnvilServices) CurrentHeight(ctx context.Context) (uint32, error) {
	return s.headerStore.CurrentHeight(ctx)
}

// --- BlockHeaderLoader ---

func (s *AnvilServices) ChainHeaderByHeight(ctx context.Context, height uint32) (*wdk.ChainBlockHeader, error) {
	raw, err := s.headerStore.HeaderAtHeight(height)
	if err != nil {
		return nil, fmt.Errorf("header at %d: %w", height, err)
	}

	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("deserialize header at %d: %w", height, err)
	}

	blockHash := hdr.BlockHash()

	return &wdk.ChainBlockHeader{
		ChainBaseBlockHeader: wdk.ChainBaseBlockHeader{
			Version:      uint32(max(0, int64(hdr.Version))), // #nosec G115 // clamped non-negative, block versions fit uint32
			PreviousHash: hdr.PrevBlock.String(),
			MerkleRoot:   hdr.MerkleRoot.String(),
			Time:         uint32(max(0, hdr.Timestamp.Unix())), // #nosec G115 // clamped non-negative, block timestamps fit uint32 until 2106
			Bits:         hdr.Bits,
			Nonce:        hdr.Nonce,
		},
		Height: uint(height),
		Hash:   blockHash.String(),
	}, nil
}

// --- Services methods ---

func (s *AnvilServices) PostFromBEEF(ctx context.Context, beef *transaction.Beef, txids []string) (wdk.PostFromBeefResult, error) {
	results := make(map[string]wdk.PostedTxID, len(txids))
	txResults := make([]wdk.PostedTxID, 0, len(txids))
	for _, node := range walletBroadcastOrder(beef, txids) {
		result := s.postWalletNode(ctx, node, results)
		results[node.txid] = result
		txResults = append(txResults, result)
	}

	return wdk.PostFromBeefResult{
		&wdk.PostFromBEEFServiceResult{
			Name: "anvil",
			PostedBEEFResult: &wdk.PostedBEEF{
				TxIDResults: txResults,
			},
		},
	}, nil
}

func (s *AnvilServices) postWalletTransaction(ctx context.Context, txid string, tx *transaction.Transaction) wdk.PostedTxID {
	posted, admittedTxID := s.submitWalletTransaction(ctx, txid, tx)
	if admittedTxID != "" && admittedTxID == txid && !logquiet.Quiet(ctx) &&
		ctx.Value(internalizedTransactionKey{}) == nil && s.logger.Enabled(ctx, slog.LevelInfo) && s.isOutgoingTransaction(ctx, txid) {
		s.logger.InfoContext(ctx, "wallet transaction admitted to mempool", "txid", txid)
	}
	return posted
}

func (s *AnvilServices) isOutgoingTransaction(ctx context.Context, txid string) bool {
	if s.walletStore == nil {
		return true
	}
	store := s.walletStore.Load()
	if store == nil {
		return false
	}
	count, err := store.TransactionEntity().Read().TxID().Equals(txid).IsOutgoing().Equals(true).Count(ctx)
	return err == nil && count > 0
}

// submitWalletTransaction returns the local admission's ID for the wallet post diagnostic.
func (s *AnvilServices) submitWalletTransaction(ctx context.Context, txid string, tx *transaction.Transaction) (wdk.PostedTxID, string) {
	if s.broadcaster == nil {
		result := s.ambiguousResult(ctx, txid, "no broadcaster configured")
		result.Error = fmt.Errorf("no broadcaster configured")
		return result, ""
	}

	submitCtx, cancel := context.WithTimeout(ctx, walletBroadcastDeadline)
	answer, submitErr := s.broadcaster.BroadcastToARCTxContextWithOptions(submitCtx, tx, txrelay.SubmitOptions{
		ResolveDuplicates: true,
	})
	cancel()

	if walletBroadcastAccepted(txid, answer) {
		s.broadcasts.recordBoundAccepted(txid, answer)
		admitted, err := s.broadcaster.BroadcastRawContext(ctx, tx.Bytes())
		if err != nil {
			return s.ambiguousResult(ctx, txid, fmt.Sprintf("local admission failed: %v", err)), ""
		}
		return walletAcceptedResult(txid), admitted.TxID
	}

	if walletBroadcastRefused(txid, answer) {
		message := boundedWalletAnswer(answer.Message)
		// A log-quiet caller's line (internal/logquiet) goes to debug.
		s.logger.Log(ctx, logquiet.Level(ctx, slog.LevelWarn), "wallet transaction refused by broadcaster")
		return wdk.PostedTxID{
			Result: wdk.PostedTxIDResultError,
			TxID:   txid,
			Data:   message,
			Notes: wdk.HistoryNotes{&wdk.HistoryNote{
				When:       time.Now(),
				What:       "walletBroadcastRefused",
				Attributes: map[string]any{"message": message},
			}},
		}, ""
	}

	message := walletLastBroadcastAnswer(answer, submitErr)
	admitted, err := s.broadcaster.BroadcastRawContext(ctx, tx.Bytes())
	if err != nil {
		message = boundedWalletAnswer(message + "; local admission failed: " + err.Error())
		return s.ambiguousResult(ctx, txid, message), ""
	}
	return s.ambiguousResult(ctx, txid, message), admitted.TxID
}

func (s *AnvilServices) ambiguousResult(ctx context.Context, txid, answer string) wdk.PostedTxID {
	answer = boundedWalletAnswer(answer)
	// A log-quiet caller's line (internal/logquiet) goes to debug and spends
	// no warning slot.
	if logquiet.Quiet(ctx) {
		s.logger.DebugContext(ctx, "wallet transaction is still waiting for broadcaster acceptance")
	} else if s.broadcasts.markAmbiguousLogged(txid) {
		s.logger.WarnContext(ctx, "wallet transaction is still waiting for broadcaster acceptance")
	}
	return walletAmbiguousResult(txid, answer)
}

func (s *AnvilServices) runWalletPost(ctx context.Context, txid string, post func() wdk.PostedTxID) (result wdk.PostedTxID) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			if len(stack) > walletRetryStackLimit {
				stack = stack[:walletRetryStackLimit]
			}
			panicType := fmt.Sprintf("%T", recovered)
			if logquiet.Quiet(ctx) {
				s.logger.ErrorContext(ctx, "wallet transaction post panicked",
					"panic_type", panicType, "stack", logaddr.PanicStack(string(stack)))
				result = s.ambiguousResult(ctx, txid, "wallet broadcast panicked: "+panicType)
				return
			}
			s.logger.ErrorContext(ctx, "wallet transaction post panicked",
				"panic_type", panicType, "stack", logaddr.PanicStack(string(stack)))
			result = s.ambiguousResult(ctx, txid, "wallet broadcast panicked: "+panicType)
		}
	}()
	return post()
}

func walletBroadcastAccepted(txid string, answer *txrelay.BroadcastResult) bool {
	return answer != nil && answer.TxID == txid && answer.Accepted &&
		(answer.Status == "SEEN_ON_NETWORK" || answer.Status == "MINED")
}

func walletBroadcastRefused(txid string, answer *txrelay.BroadcastResult) bool {
	return answer != nil && answer.TxID == txid && answer.Status == "REJECTED"
}

func walletLastBroadcastAnswer(answer *txrelay.BroadcastResult, submitErr error) string {
	if submitErr != nil {
		if strings.Contains(submitErr.Error(), "ARC is not configured") {
			return "no broadcaster configured"
		}
		return boundedWalletAnswer(submitErr.Error())
	}
	if answer == nil {
		return "empty broadcaster answer"
	}
	if answer.Message != "" {
		return boundedWalletAnswer(answer.Message)
	}
	if answer.Status != "" {
		return boundedWalletAnswer("broadcaster status: " + answer.Status)
	}
	return "empty broadcaster answer"
}

func walletAmbiguousResult(txid, answer string) wdk.PostedTxID {
	answer = boundedWalletAnswer(answer)
	return wdk.PostedTxID{
		Result: wdk.PostedTxIDResultError,
		TxID:   txid,
		Data:   answer,
		Error:  fmt.Errorf("ambiguous broadcaster answer: %s", answer),
	}
}

func boundedWalletAnswer(message string) string {
	message = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, message)
	if len(message) > walletBroadcastAnswerLimit {
		return message[:walletBroadcastAnswerLimit]
	}
	return message
}

func (s *AnvilServices) FindChainTipHeader(ctx context.Context) (*wdk.ChainBlockHeader, error) {
	tip := s.headerStore.Tip()
	return s.ChainHeaderByHeight(ctx, tip)
}

func (s *AnvilServices) RawTx(ctx context.Context, txID string) (wdk.RawTxResult, error) {
	beefBytes, err := s.proofStore.GetBEEF(txID)
	if err != nil {
		return wdk.RawTxResult{TxID: txID, Name: "anvil"}, nil
	}
	tx, err := transaction.NewTransactionFromBEEF(beefBytes)
	if err != nil {
		return wdk.RawTxResult{TxID: txID, Name: "anvil"}, nil
	}
	return wdk.RawTxResult{
		TxID:  txID,
		Name:  "anvil",
		RawTx: tx.Bytes(),
	}, nil
}

func (s *AnvilServices) GetBEEF(ctx context.Context, txID string, knownTxIDs []string) (*transaction.Beef, error) {
	beefBytes, err := s.proofStore.GetBEEF(txID)
	if err != nil {
		return nil, errors.New("BEEF not found for the transaction")
	}
	return transaction.NewBeefFromBytes(beefBytes)
}

// NLockTimeIsFinal is the canonical toolbox check (wdk.NLockTimeIsFinal, as
// in services.WalletServices): a height lock is final at or below this
// node's header tip, a time lock at or before now, and a transaction whose
// inputs all carry the final sequence is final whatever its lock time.
func (s *AnvilServices) NLockTimeIsFinal(ctx context.Context, txOrLockTime any) (bool, error) {
	isFinal, err := wdk.NLockTimeIsFinal(ctx, s, txOrLockTime)
	if err != nil {
		return false, fmt.Errorf("failed to parse nLockTime or final: %w", err)
	}
	return isFinal, nil
}
