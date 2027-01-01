package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// OwedPair identifies a stored admission requiring index completion.
type OwedPair struct {
	Topic string
	Txid  chainhash.Hash
}

func parseOwedKey(key []byte) (OwedPair, bool) {
	qualified := string(key[len(owedPrefix):])
	end := strings.LastIndexByte(qualified, ':')
	if end < 0 || len(qualified)-end-1 != 2*chainhash.HashSize {
		return OwedPair{}, false
	}
	id, err := chainhash.NewHashFromHex(qualified[end+1:])
	if err != nil || id.String() != qualified[end+1:] {
		return OwedPair{}, false
	}
	return OwedPair{qualified[:end], *id}, true
}

// OwedPairs snapshots the keys for one pass. Valid entries remain retryable
// when the scan also encounters a damaged key.
func (s *Storage) OwedPairs(ctx context.Context) ([]OwedPair, error) {
	var pairs []OwedPair
	err := s.scanOwedPairs(ctx, func(pair OwedPair, _ []byte) { pairs = append(pairs, pair) })
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return pairs, err
}

// scanOwedPairs visits the snapshot's debt rows without retaining them. The
// value is valid only during visit.
func (s *Storage) scanOwedPairs(ctx context.Context, visit func(OwedPair, []byte)) error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(owedPrefix)), nil)
	defer iter.Release()
	var scanErr error
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pair, ok := parseOwedKey(iter.Key()); !ok {
			scanErr = errors.New("storage: invalid owed key")
		} else if pair.Topic != "" {
			visit(pair, iter.Value())
		}
	}
	return errors.Join(scanErr, iter.Error())
}

// ScanBootOwedPairs also identifies reconstructed admissions for boot metrics.
func (s *Storage) ScanBootOwedPairs(ctx context.Context, visit func(OwedPair, bool)) error {
	return s.scanOwedPairs(ctx, func(pair OwedPair, value []byte) {
		record, err := decodeOwedRecord(value)
		visit(pair, err == nil && record.BootSweep)
	})
}

var ErrUndecodableOwed = errors.New("storage: undecodable owed record")
var ErrMismatchedCompletionOutput = errors.New("storage: completion output does not match its key")
var errUndecodableCompletionOutput = errors.New("storage: undecodable completion output")

// IsDamagedCompletionOutput separates bad stored values from failed reads.
func IsDamagedCompletionOutput(err error) bool {
	return errors.Is(err, ErrMismatchedCompletionOutput) || errors.Is(err, errUndecodableCompletionOutput)
}

// ReadOwed returns nil if the pair has already completed.
func (s *Storage) ReadOwed(pair OwedPair) (*OwedRecord, error) {
	body, err := s.db.Get(owedKey(pair.Topic, &pair.Txid), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := decodeOwedRecord(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUndecodableOwed, err)
	}
	return &record, nil
}

// CompletionOutput reads only the primary output state for replay, including
// the stored spender, without hydrating any ancillary indexes.
func (s *Storage) CompletionOutput(topic string, outpoint *transaction.Outpoint) (present, spent bool, spender *chainhash.Hash, err error) {
	body, err := s.db.Get(outputKey(topic, outpoint), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, false, nil, nil
	}
	if err != nil {
		return false, false, nil, err
	}
	rec, err := decodeRecord(body)
	if err != nil {
		return false, false, nil, fmt.Errorf("%w: %w", errUndecodableCompletionOutput, err)
	}
	if rec.Topic != topic || rec.Index != outpoint.Index || rec.TxidHex != outpoint.Txid.String() {
		return false, false, nil, ErrMismatchedCompletionOutput
	}
	return true, rec.Spent, rec.SpendingTxid, nil
}

var ErrUnreadableCompletionBEEF = errors.New("storage: unreadable completion BEEF")

// CompletionTransaction reads the exact stored transaction for a notification.
// Missing BEEF returns nil, while damaged BEEF returns ErrUnreadableCompletionBEEF.
func (s *Storage) CompletionTransaction(txid *chainhash.Hash) (*transaction.Transaction, error) {
	return ReadStoredTransaction(s.db, txid)
}

type storedBEEFReader interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}

// ReadStoredTransaction reads the exact transaction from the caller's storage view.
func ReadStoredTransaction(view storedBEEFReader, txid *chainhash.Hash) (*transaction.Transaction, error) {
	beef, err := readStoredBEEF(view, txid)
	if err != nil || beef == nil {
		return nil, err
	}
	return completionTransaction(beef, txid)
}

func completionTransaction(beef *transaction.Beef, txid *chainhash.Hash) (*transaction.Transaction, error) {
	tx := beef.FindTransactionByHash(txid)
	if tx == nil {
		return nil, ErrUnreadableCompletionBEEF
	}
	return tx, nil
}

// CompletionAdmission rebuilds the admission payload and reports its output count.
func (s *Storage) CompletionAdmission(txid *chainhash.Hash) ([]byte, int, error) {
	beef, err := s.completionBEEF(txid)
	if err != nil || beef == nil {
		return nil, 0, err
	}
	tx, err := completionTransaction(beef, txid)
	if err != nil {
		return nil, 0, err
	}
	body, err := completionAtomicBytes(beef, txid)
	return body, len(tx.Outputs), err
}

// CompletionAtomicBEEF rebuilds a callback payload from stored BEEF.
func (s *Storage) CompletionAtomicBEEF(txid *chainhash.Hash) ([]byte, error) {
	beef, err := s.completionBEEF(txid)
	if err != nil || beef == nil {
		return nil, err
	}
	return completionAtomicBytes(beef, txid)
}

func (s *Storage) completionBEEF(txid *chainhash.Hash) (*transaction.Beef, error) {
	return readStoredBEEF(s.db, txid)
}

func readStoredBEEF(view storedBEEFReader, txid *chainhash.Hash) (*transaction.Beef, error) {
	if txid == nil {
		return nil, nil
	}
	blob, err := view.Get(beefKey(txid), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	beef, err := normalizedBeefFromBytes(blob, txid)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadableCompletionBEEF, err)
	}
	return beef, nil
}

func completionAtomicBytes(beef *transaction.Beef, txid *chainhash.Hash) ([]byte, error) {
	body, err := beef.AtomicBytes(txid)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadableCompletionBEEF, err)
	}
	return body, nil
}
