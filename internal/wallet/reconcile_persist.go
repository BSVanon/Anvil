package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	reconcileSettledFilename = "wallet-reconcile-settled.json"
	reconcileSettledVersion  = 1
	reconcileGenerationPage  = 1000
)

type generationPart struct {
	Count       uint64 `json:"count"`
	HighID      uint   `json:"high_id,omitempty"`
	HighKey     string `json:"high_key,omitempty"`
	HighUpdated int64  `json:"high_updated,omitempty"`
	Digest      string `json:"digest"`
}

// reconcileGeneration fingerprints every toolbox row family the three passes
// read, plus their auxiliary records and the local-chain anchor of the reorg
// checkpoint. Counts and high-water marks make additions explicit; the digest
// also catches in-place changes and count-preserving substitutions.
type reconcileGeneration struct {
	Identity     string         `json:"identity"`
	Transactions generationPart `json:"transactions"`
	Pending      generationPart `json:"pending"`
	Failed       generationPart `json:"failed"`
	KnownTxs     generationPart `json:"known_txs"`
	Outputs      generationPart `json:"outputs"`
	UserUTXOs    generationPart `json:"user_utxos"`
	Auxiliary    generationPart `json:"auxiliary"`
	ReorgAnchor  string         `json:"reorg_anchor,omitempty"`
}

type reconcileSettledState struct {
	Version    int                 `json:"version"`
	Policy     string              `json:"policy"`
	Generation reconcileGeneration `json:"generation"`
	Snapshot   ReconcileSnapshot   `json:"snapshot"`
}

type reconcileGenerationSource interface {
	generation(context.Context) (reconcileGeneration, error)
}

type reconcilePersistence struct {
	path          string
	policy        string
	source        reconcileGenerationSource
	baseline      reconcileGeneration
	loaded        bool
	retryPersist  bool
	inconclusive  int
	restarting    bool
	mutations     func() uint64
	inFlight      func() int64
	beforeRestore func()
	beforePersist func()
}

type providerGenerationSource struct {
	provider    *storage.Provider
	identityKey string
	headers     *headers.Store
}

type generationAccumulator struct {
	rows        [][]byte
	count       uint64
	highID      uint
	highKey     string
	highUpdated int64
}

func (a *generationAccumulator) add(value any, id uint, key string, updated time.Time) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	a.rows = append(a.rows, raw)
	a.count++
	a.highID = max(a.highID, id)
	if key > a.highKey {
		a.highKey = key
	}
	a.highUpdated = max(a.highUpdated, updated.UnixNano())
	return nil
}

func (a *generationAccumulator) finish() generationPart {
	sort.Slice(a.rows, func(i, j int) bool { return bytes.Compare(a.rows[i], a.rows[j]) < 0 })
	h := sha256.New()
	var size [8]byte
	for _, row := range a.rows {
		binary.BigEndian.PutUint64(size[:], uint64(len(row)))
		_, _ = h.Write(size[:])
		_, _ = h.Write(row)
	}
	return generationPart{
		Count: a.count, HighID: a.highID, HighKey: a.highKey,
		HighUpdated: a.highUpdated, Digest: hex.EncodeToString(h.Sum(nil)),
	}
}

func (s *providerGenerationSource) generation(ctx context.Context) (reconcileGeneration, error) {
	identity := sha256.Sum256([]byte(s.identityKey))
	out := reconcileGeneration{Identity: hex.EncodeToString(identity[:])}
	userID, err := providerWalletUserID(ctx, s.provider, s.identityKey)
	if err != nil {
		return out, err
	}
	if userID == nil {
		return out, nil
	}
	txPart, pendingPart, failedPart, txids, err := s.transactions(ctx, *userID)
	if err != nil {
		return out, err
	}
	knownPart, inputKeys, err := s.knownTxs(ctx)
	if err != nil {
		return out, err
	}
	outputPart, err := s.outputs(ctx, *userID)
	if err != nil {
		return out, err
	}
	utxoPart, err := s.userUTXOs(ctx, *userID)
	if err != nil {
		return out, err
	}
	auxPart, anchor, err := s.auxiliary(ctx, txids, inputKeys)
	if err != nil {
		return out, err
	}
	out.Transactions, out.KnownTxs = txPart, knownPart
	out.Pending, out.Failed = pendingPart, failedPart
	out.Outputs, out.UserUTXOs = outputPart, utxoPart
	out.Auxiliary, out.ReorgAnchor = auxPart, anchor
	return out, nil
}

func (s *providerGenerationSource) transactions(ctx context.Context, userID int) (generationPart, generationPart, generationPart, []string, error) {
	var acc, pending, failed generationAccumulator
	var txids []string
	for offset := 0; ; offset += reconcileGenerationPage {
		rows, err := s.provider.TransactionEntity().Read().Paged(reconcileGenerationPage, offset, false).
			UserID().Equals(userID).Find(ctx)
		if err != nil {
			return generationPart{}, generationPart{}, generationPart{}, nil, err
		}
		for _, row := range rows {
			if row == nil {
				continue
			}
			key := ""
			if row.TxID != nil {
				key = *row.TxID
				txids = append(txids, key)
			}
			if err := acc.add(row, row.ID, key, row.UpdatedAt); err != nil {
				return generationPart{}, generationPart{}, generationPart{}, nil, err
			}
			if inReconcileScope(row.Status) {
				if err := pending.add(row, row.ID, key, row.UpdatedAt); err != nil {
					return generationPart{}, generationPart{}, generationPart{}, nil, err
				}
			}
			if row.Status == wdk.TxStatusFailed {
				if err := failed.add(row, row.ID, key, row.UpdatedAt); err != nil {
					return generationPart{}, generationPart{}, generationPart{}, nil, err
				}
			}
		}
		if len(rows) < reconcileGenerationPage {
			return acc.finish(), pending.finish(), failed.finish(), txids, nil
		}
	}
}

func (s *providerGenerationSource) knownTxs(ctx context.Context) (generationPart, []string, error) {
	var acc generationAccumulator
	inputs := make(map[string]bool)
	for offset := 0; ; offset += reconcileGenerationPage {
		rows, err := s.provider.KnownTxEntity().Read().Paged(reconcileGenerationPage, offset, false).Find(ctx)
		if err != nil {
			return generationPart{}, nil, err
		}
		for _, row := range rows {
			if row == nil {
				continue
			}
			if err := acc.add(row, 0, row.TxID, row.UpdatedAt); err != nil {
				return generationPart{}, nil, err
			}
			if len(row.RawTx) > 0 {
				tx, err := transaction.NewTransactionFromBytes(row.RawTx)
				if err != nil {
					return generationPart{}, nil, fmt.Errorf("read known transaction %s: %w", row.TxID, err)
				}
				for _, input := range tx.Inputs {
					if input.SourceTXID != nil {
						inputs[reconcileOutpoint(input)] = true
					}
				}
			}
		}
		if len(rows) < reconcileGenerationPage {
			keys := make([]string, 0, len(inputs))
			for key := range inputs {
				keys = append(keys, key)
			}
			return acc.finish(), keys, nil
		}
	}
}

func (s *providerGenerationSource) outputs(ctx context.Context, userID int) (generationPart, error) {
	var acc generationAccumulator
	for offset := 0; ; offset += reconcileGenerationPage {
		rows, err := s.provider.OutputsEntity().Read().Paged(reconcileGenerationPage, offset, false).
			UserID().Equals(userID).Find(ctx)
		if err != nil {
			return generationPart{}, err
		}
		for _, row := range rows {
			if row != nil {
				if err := acc.add(row, row.ID, "", row.UpdatedAt); err != nil {
					return generationPart{}, err
				}
			}
		}
		if len(rows) < reconcileGenerationPage {
			return acc.finish(), nil
		}
	}
}

func (s *providerGenerationSource) userUTXOs(ctx context.Context, userID int) (generationPart, error) {
	var acc generationAccumulator
	for offset := 0; ; offset += reconcileGenerationPage {
		rows, err := s.provider.UserUTXOEntity().Read().Paged(reconcileGenerationPage, offset, false).UserID(userID).Find(ctx)
		if err != nil {
			return generationPart{}, err
		}
		for _, row := range rows {
			if row != nil {
				if err := acc.add(row, row.OutputID, "", row.CreatedAt); err != nil {
					return generationPart{}, err
				}
			}
		}
		if len(rows) < reconcileGenerationPage {
			return acc.finish(), nil
		}
	}
}

func (s *providerGenerationSource) auxiliary(ctx context.Context, txids, inputKeys []string) (generationPart, string, error) {
	keys := []string{
		reconcileCursorKey, reconcileFillCursorKey, reconcileStrandedCount,
		reconcileReorgCheckKey, reconcileReorgCursorKey,
	}
	for _, txid := range txids {
		keys = append(keys, reconcileDeadPrefix+txid)
	}
	for _, input := range inputKeys {
		keys = append(keys, reconcileSweepPrefix+input, reconcileStrandedPrefix+input)
	}
	sort.Strings(keys)
	var acc generationAccumulator
	for _, key := range keys {
		value, found, err := s.provider.GetKeyValue(ctx, key)
		if err != nil {
			return generationPart{}, "", err
		}
		if err := acc.add(struct {
			Key   string `json:"key"`
			Found bool   `json:"found"`
			Value []byte `json:"value,omitempty"`
		}{key, found, value}, 0, key, time.Time{}); err != nil {
			return generationPart{}, "", err
		}
	}
	anchor, err := s.reorgAnchor(ctx)
	return acc.finish(), anchor, err
}

func (s *providerGenerationSource) reorgAnchor(ctx context.Context) (string, error) {
	if s.headers == nil {
		return "", nil
	}
	value, found, err := s.provider.GetKeyValue(ctx, reconcileReorgCheckKey)
	if err != nil || !found {
		return "", err
	}
	var check reorgCheck
	if json.Unmarshal(value, &check) != nil || check.Hash == "" {
		return "", nil
	}
	hash, err := s.headers.HashAtHeight(check.Height)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%s", check.Height, hash.String()), nil
}

func reconcilePolicy(cfg ReconcileConfig) string {
	raw, _ := json.Marshal(cfg.withDefaults())
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func readSettledState(path string) (*reconcileSettledState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm() != 0o600 {
		return nil, errors.New("wallet reconcile state has unsafe permissions")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state reconcileSettledState
	if json.Unmarshal(raw, &state) != nil || state.Version != reconcileSettledVersion || !state.Snapshot.Settled {
		return nil, errors.New("wallet reconcile state is corrupt")
	}
	return &state, nil
}

func writeSettledState(path string, state reconcileSettledState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wallet-reconcile-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return syncSettledDirectory(dir)
}

func sameGeneration(a, b reconcileGeneration) bool { return reflect.DeepEqual(a, b) }

func samePassScope(a, b reconcileGeneration) bool {
	return reflect.DeepEqual(a.Pending, b.Pending) && reflect.DeepEqual(a.Failed, b.Failed)
}
