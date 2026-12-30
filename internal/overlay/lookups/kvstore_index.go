package lookups

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// Serialize primary checks with index writes and removals. Services can
// share a database, including the two MessageBox instances.
var lookupIndexMu sync.Mutex

// --- internal helpers ------------------------------------------------------

// candidateOutpoints returns the candidate outpoint set from the most
// selective available index, in selector-priority order
// (key > controller > protocolID > tags). The caller AND-filters the
// result against the remaining predicates.
func (s *KVStoreLookupService) candidateOutpoints(key, controller, protoCanonical string, hasProto bool, tags []string) ([]*transaction.Outpoint, error) {
	switch {
	case key != "":
		return s.scanIndex(kvKeyPrefix, key)
	case controller != "":
		return s.scanIndex(kvCtrlPrefix, controller)
	case hasProto:
		return s.scanIndex(kvProtoPrefix, protoCanonical)
	default:
		// tags-only: union the per-tag buckets.
		var all []*transaction.Outpoint
		for _, tag := range tags {
			ops, err := s.scanIndex(kvTagPrefix, tag)
			if err != nil {
				return nil, err
			}
			all = append(all, ops...)
		}
		return all, nil
	}
}

// scanIndex collects every outpoint under <prefix><hex(value)>:.
func (s *KVStoreLookupService) scanIndex(prefix, value string) ([]*transaction.Outpoint, error) {
	fullPrefix := []byte(prefix + hex.EncodeToString([]byte(value)) + ":")
	var ops []*transaction.Outpoint
	err := scanPrefix(s.db, fullPrefix, func(k, _ []byte) error {
		if op, ok := decodeKVIndexOutpoint(k, len(fullPrefix)); ok {
			ops = append(ops, op)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("kvstore lookup: scan %s: %w", prefix, err)
	}
	return ops, nil
}

// removeOutpoint deletes the record + every secondary index entry.
func (s *KVStoreLookupService) removeOutpoint(txid *chainhash.Hash, vout uint32) error {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	primary := itemKey(kvItemPrefix, txid, vout)
	body, err := storage.ReadResult(s.db.Get(primary, nil))
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("kvstore lookup: read for remove: %w", err)
	}
	var rec kvstoreRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return s.db.Delete(primary, nil)
	}
	batch := new(leveldb.Batch)
	batch.Delete(primary)
	if rec.Key != "" {
		batch.Delete(kvIndexKey(kvKeyPrefix, rec.Key, txid, vout))
	}
	if rec.Controller != "" {
		batch.Delete(kvIndexKey(kvCtrlPrefix, rec.Controller, txid, vout))
	}
	if rec.ProtocolID != "" {
		batch.Delete(kvIndexKey(kvProtoPrefix, rec.ProtocolID, txid, vout))
	}
	for _, tag := range rec.Tags {
		batch.Delete(kvIndexKey(kvTagPrefix, tag, txid, vout))
	}
	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("kvstore lookup: delete batch: %w", err)
	}
	return nil
}

// kvIndexKey produces <prefix><hex(value)>:<txid>:<vout>. The value is
// hex-encoded so arbitrary UTF-8 keys/tags/protocolIDs can't break the
// ':'-delimited outpoint suffix.
func kvIndexKey(prefix, value string, txid *chainhash.Hash, vout uint32) []byte {
	return []byte(prefix + hex.EncodeToString([]byte(value)) + ":" + txid.String() + ":" + strconv.FormatUint(uint64(vout), 10))
}

// decodeKVIndexOutpoint extracts the trailing <txid>:<vout> from an index
// key, given the length of the <prefix><hex(value)>: portion.
func decodeKVIndexOutpoint(key []byte, fullPrefixLen int) (*transaction.Outpoint, bool) {
	if len(key) < fullPrefixLen {
		return nil, false
	}
	rest := string(key[fullPrefixLen:])
	idx := strings.LastIndexByte(rest, ':')
	if idx != 64 {
		return nil, false
	}
	h, err := chainhash.NewHashFromHex(rest[:64])
	if err != nil {
		return nil, false
	}
	v, err := strconv.ParseUint(rest[idx+1:], 10, 32)
	if err != nil {
		return nil, false
	}
	return &transaction.Outpoint{Txid: *h, Index: uint32(v)}, true
}

// canonicalProtocolID converts a query protocolID ([level, name] array)
// to its compact JSON form for comparison against the stored field,
// matching the canonical JSON.stringify(query.protocolID). Returns
// ("", false) when the protocolID is absent or not a 2-element array.
func canonicalProtocolID(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var arr []interface{}
	if err := json.Unmarshal(raw, &arr); err != nil {
		return "", false
	}
	if len(arr) != 2 {
		return "", false
	}
	b, err := json.Marshal(arr)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// tagsMatch reports whether recordTags satisfy queryTags under the given
// mode: "all" requires every query tag present; "any" requires at least
// one.
func tagsMatch(recordTags, queryTags []string, mode string) bool {
	if len(queryTags) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(recordTags))
	for _, t := range recordTags {
		have[t] = struct{}{}
	}
	if mode == "any" {
		for _, t := range queryTags {
			if _, ok := have[t]; ok {
				return true
			}
		}
		return false
	}
	// "all"
	for _, t := range queryTags {
		if _, ok := have[t]; !ok {
			return false
		}
	}
	return true
}
