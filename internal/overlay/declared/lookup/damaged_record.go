package lookup

import (
	"bytes"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func decodePrimaryRecord(encoded, primary []byte) (storedRecord, bool) {
	trimmed := bytes.TrimSpace(encoded)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return storedRecord{}, false
	}
	record, ok := decodeRecord(trimmed)
	// Rows written before the identity was stored still take it from the key.
	return record, ok && (record.Outpoint == nil || *record.Outpoint == string(primary))
}

func (s *LookupService) damagePrefix() []byte { return append(bytes.Clone(s.namespace), 'x', ':') }

func (s *LookupService) damageKey(point *transaction.Outpoint) []byte {
	return append(s.damagePrefix(), declared.PrimaryKey(point.Txid, point.Index)...)
}

func (s *LookupService) previousDamage(point *transaction.Outpoint, track bool) error {
	if !track {
		return nil
	}
	present, err := storage.ReadResult(s.db.Has(s.damageKey(point), nil))
	if present && err == nil {
		return errDamagedRecord
	}
	return err
}

// ConfirmDamagedCompletionRecord retires a damage receipt after its
// disposition is durable. The receipt's presence is sufficient evidence.
func (s *LookupService) ConfirmDamagedCompletionRecord(point *transaction.Outpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := s.damageKey(point)
	present, err := storage.ReadResult(s.db.Has(key, nil))
	if err != nil || !present {
		return err
	}
	return s.db.Delete(key, &opt.WriteOptions{Sync: true})
}

// dropDamagedRecord runs with mu held. Rebuild usage from surviving stored
// bytes because the damaged value cannot describe the original index links.
func (s *LookupService) dropDamagedRecord(primary []byte, point *transaction.Outpoint, spender *chainhash.Hash, attempt *IntentToken, track bool) error {
	batch := new(leveldb.Batch)
	used, err := s.scanUsageKeeping(func(key, value []byte) bool {
		if bytes.Equal(key, primary) || (bytes.HasPrefix(key, s.index) &&
			(bytes.HasSuffix(key, primary) || bytes.Equal(value, primary))) {
			batch.Delete(key)
			return false
		}
		return true
	})
	if err != nil {
		return err
	}
	if err := s.retireDamagedTransition(batch, point, spender, attempt); err != nil {
		return err
	}
	if track {
		batch.Put(s.damageKey(point), []byte{1})
	}
	s.setUsageBatch(batch, used)
	if err := s.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
		return err
	}
	s.used = used
	s.generation.Add(1)
	return errDamagedRecord
}

func (s *LookupService) retireDamagedTransition(batch *leveldb.Batch, point *transaction.Outpoint, spender *chainhash.Hash, attempt *IntentToken) error {
	if attempt == nil {
		return nil
	}
	key := s.pendingKey(point)
	value, err := storage.ReadResult(s.db.Get(key, nil))
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	remaining, _ := filterPending(value, func(record pendingTransition) bool {
		if record.attempt != *attempt {
			return true
		}
		switch record.kind {
		case pendingAdmission:
			return record.txid != point.Txid
		case pendingRemoval:
			return spender == nil || record.txid != *spender
		default:
			return true
		}
	})
	if len(remaining) == 0 {
		batch.Delete(key)
	} else if !bytes.Equal(remaining, value) {
		batch.Put(key, remaining)
	}
	return nil
}
