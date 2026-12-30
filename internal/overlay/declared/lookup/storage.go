package lookup

import (
	"bytes"
	"encoding/binary"
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func (s *LookupService) primaryKey(txid chainhash.Hash, vout uint32) []byte {
	return append(bytes.Clone(s.primary), declared.PrimaryKey(txid, vout)...)
}

func (s *LookupService) secondaryKey(index string, valueKey, primary []byte) []byte {
	key := s.secondaryPrefix(index, valueKey)
	key = append(key, primary...)
	return key
}

func (s *LookupService) secondaryPrefix(index string, valueKey []byte) []byte {
	key := make([]byte, 0, len(s.index)+len(index)+len(valueKey)+5)
	key = append(key, s.index...)
	key = append(key, index...)
	key = append(key, 0)
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(valueKey)))
	key = append(key, length[:]...)
	key = append(key, valueKey...)
	return key
}

func (s *LookupService) storeCaptures(txid *chainhash.Hash, vout uint32, captures declared.Captures, admittedAt *int64) error {
	return s.storeCapturesForAttempt(txid, vout, captures, admittedAt, nil, false, false)
}

func (s *LookupService) storeCapturesForAttempt(txid *chainhash.Hash, vout uint32, captures declared.Captures, admittedAt *int64, attempt *IntentToken, preserveTime, trackDamage bool) error {
	if txid == nil {
		return errBadEvent
	}
	entries, err := declared.IndexEntries(*s.declaration, captures)
	if err != nil {
		return err
	}
	identity := string(declared.PrimaryKey(*txid, vout))
	record := storedRecord{Outpoint: &identity, AdmittedAt: cloneInt64(admittedAt)}
	for _, name := range s.storedCaptureNames() {
		value, present := captures.Get(name)
		record.Captures = append(record.Captures, storedCapture{Name: name, Present: present, Value: value})
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		identity := entry.Index + "\x00" + string(entry.Key)
		if _, duplicate := seen[identity]; duplicate {
			continue
		}
		seen[identity] = struct{}{}
		record.Indexes = append(record.Indexes, storedIndex{Name: entry.Index, Key: bytes.Clone(entry.Key)})
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return errBadStore
	}
	primary := s.primaryKey(*txid, vout)
	return s.replace(primary, encoded, record, txid, attempt, preserveTime, trackDamage)
}

func (s *LookupService) storedCaptureNames() []string {
	names := append([]string(nil), s.declaration.Lookup.Record...)
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		seen[name] = true
	}
	add := func(name string) {
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	if expiry := s.declaration.Lookup.HideExpired; expiry != nil {
		add(expiry.Capture)
	}
	for _, field := range s.declaration.Lookup.Legacy.Fields {
		if field.Capture != nil {
			add(*field.Capture)
		}
	}
	return names
}

func (s *LookupService) replace(primary, encoded []byte, record storedRecord, txid *chainhash.Hash, attempt *IntentToken, preserveTime, trackDamage bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return errClearIncomplete
	}
	outpoint, ok := primaryOutpoint(primary[len(s.primary):])
	if !ok {
		return errBadStore
	}
	if err := s.previousDamage(outpoint, trackDamage); err != nil {
		return err
	}
	var old storedRecord
	oldEncoded, err := storage.ReadResult(s.db.Get(primary, nil))
	oldBytes := int64(0)
	if err == nil {
		old, ok = decodePrimaryRecord(oldEncoded, primary[len(s.primary):])
		if !ok {
			return s.dropDamagedRecord(primary, outpoint, nil, attempt, trackDamage)
		}
		oldBytes = s.recordBytes(primary, oldEncoded, old)
		if preserveTime {
			record.AdmittedAt = old.AdmittedAt
			record.Outpoint = old.Outpoint
			encoded, err = json.Marshal(record)
			if err != nil {
				return errBadStore
			}
		}
	} else if !isNotFound(err) {
		return err
	}
	newBytes := s.recordBytes(primary, encoded, record)
	batch := new(leveldb.Batch)
	if err := s.retirePendingTransitionBatch(batch, outpoint, pendingAdmission, txid, attempt); err != nil {
		return err
	}
	if bytes.Equal(oldEncoded, encoded) {
		if batch.Len() == 0 {
			return nil
		}
		return s.db.Write(batch, nil)
	}
	if oldEncoded != nil {
		s.deleteRecordBatch(batch, primary, old)
	}
	batch.Put(primary, encoded)
	for _, index := range record.Indexes {
		batch.Put(s.secondaryKey(index.Name, index.Key, primary), primary)
	}
	s.setUsageBatch(batch, s.used-oldBytes+newBytes)
	if err := s.db.Write(batch, nil); err != nil {
		return err
	}
	s.used += newBytes - oldBytes
	s.generation.Add(1)
	return nil
}

func (s *LookupService) setUsageBatch(batch *leveldb.Batch, used int64) {
	if used == 0 {
		batch.Delete(s.usageKey)
		return
	}
	batch.Put(s.usageKey, usageValue(used))
}

func (s *LookupService) recordBytes(primary, encoded []byte, record storedRecord) int64 {
	total := int64(len(primary) + len(encoded))
	for _, index := range record.Indexes {
		key := s.secondaryKey(index.Name, index.Key, primary)
		total += int64(len(key) + len(primary))
	}
	return total
}

func (s *LookupService) deleteRecordBatch(batch *leveldb.Batch, primary []byte, record storedRecord) {
	batch.Delete(primary)
	for _, index := range record.Indexes {
		batch.Delete(s.secondaryKey(index.Name, index.Key, primary))
	}
}

func (s *LookupService) remove(outpoint *transaction.Outpoint) error {
	return s.removeForAttempt(outpoint, nil, nil, false)
}

func (s *LookupService) removeForAttempt(outpoint *transaction.Outpoint, txid *chainhash.Hash, attempt *IntentToken, trackDamage bool) error {
	primary := s.primaryKey(outpoint.Txid, outpoint.Index)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return errClearIncomplete
	}
	if err := s.previousDamage(outpoint, trackDamage); err != nil {
		return err
	}
	encoded, err := storage.ReadResult(s.db.Get(primary, nil))
	if isNotFound(err) {
		batch := new(leveldb.Batch)
		if err := s.retirePendingTransitionBatch(batch, outpoint, pendingRemoval, txid, attempt); err != nil {
			return err
		}
		return s.db.Write(batch, nil)
	}
	if err != nil {
		return err
	}
	record, ok := decodePrimaryRecord(encoded, primary[len(s.primary):])
	if !ok {
		return s.dropDamagedRecord(primary, outpoint, txid, attempt, trackDamage)
	}
	batch := new(leveldb.Batch)
	s.deleteRecordBatch(batch, primary, record)
	if err := s.retirePendingTransitionBatch(batch, outpoint, pendingRemoval, txid, attempt); err != nil {
		return err
	}
	used := s.used - s.recordBytes(primary, encoded, record)
	s.setUsageBatch(batch, used)
	if err := s.db.Write(batch, nil); err != nil {
		return err
	}
	s.used = used
	s.generation.Add(1)
	return nil
}

func decodeRecord(encoded []byte) (storedRecord, bool) {
	var record storedRecord
	if json.Unmarshal(encoded, &record) != nil {
		return storedRecord{}, false
	}
	return record, true
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func captureValue(record storedRecord, name string) (declared.ConvertedValue, bool) {
	for _, capture := range record.Captures {
		if capture.Name == name {
			return capture.Value, capture.Present
		}
	}
	return declared.ConvertedValue{}, false
}

func indexValue(record storedRecord, name string) ([]byte, bool) {
	for _, index := range record.Indexes {
		if index.Name == name {
			return index.Key, true
		}
	}
	return nil, false
}
