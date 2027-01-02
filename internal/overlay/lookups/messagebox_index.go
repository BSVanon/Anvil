package lookups

// The LevelDB index-key scheme behind MessageBoxLookupService (messagebox.go):
// encoding/decoding the <mbIDPrefix><identityKeyLower>:<invertedTime>:<txid>:
// <vout> key, and the scans built on it (currentRecords, CurrentHosts) plus
// the removal path (removeOutpoint) that keeps the index in step with the
// primary record.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// errMBScanLimitReached is returned by currentRecords' scanPrefix
// callback to stop the scan once limit hits are collected. It is
// not a real error — scanPrefix propagates whatever the callback
// returns, and currentRecords recognises this sentinel and swallows it.
var errMBScanLimitReached = errors.New("messagebox lookup: scan limit reached")

const (
	mbRecipientIndexMarker = overlay.MessageBoxRecipientIndexMarker
	mbRecipientRepairBatch = 128
)

// ensureRecipientIndex reconciles keys left by earlier admissions against
// the original primary records, which remain the source of recipient and time.
// The index mutex excludes admissions and removals during each pass.
// A lookup waits for a completed pass before reading the index.
func (s *MessageBoxLookupService) ensureRecipientIndex() error {
	if s.recipientIndexReady.Load() {
		return nil
	}
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	if s.recipientIndexReady.Load() {
		return nil
	}
	marker := []byte(mbRecipientIndexMarker)
	body, err := storage.ReadResult(s.db.Get(marker, nil))
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("messagebox lookup: read recipient index marker: %w", err)
	}
	if err == nil && len(body) == 0 {
		s.recipientIndexReady.Store(true)
		return nil
	}

	batch := new(leveldb.Batch)
	flush := func() error {
		if err := s.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
			return err
		}
		batch.Reset()
		return nil
	}
	flushIfFull := func() error {
		if batch.Len() == mbRecipientRepairBatch {
			return flush()
		}
		return nil
	}
	err = scanPrefix(s.db, []byte(mbIDPrefix), func(key, _ []byte) error {
		end := bytes.IndexByte(key[len(mbIDPrefix):], ':')
		if end >= 0 {
			op, ok := decodeMBIndexOutpoint(key, len(mbIDPrefix)+end+1)
			if ok {
				body, err := storage.ReadResult(s.db.Get(itemKey(mbItemPrefix, &op.Txid, op.Index), nil))
				if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
					return err
				}
				var rec messageboxRecord
				if err == nil && json.Unmarshal(body, &rec) == nil &&
					bytes.Equal(key, mbIndexKey(rec.IdentityKey, rec.AdmittedAt, &op.Txid, op.Index)) {
					return nil
				}
			}
		}
		batch.Delete(key)
		return flushIfFull()
	})
	if err != nil {
		return fmt.Errorf("messagebox lookup: scan recipient index: %w", err)
	}
	err = scanPrefix(s.db, []byte(mbItemPrefix), func(key, body []byte) error {
		op, ok := decodeItemKeyOutpoint(key, mbItemPrefix)
		var rec messageboxRecord
		if !ok || json.Unmarshal(body, &rec) != nil {
			return nil
		}
		recipient := mbIndexKey(rec.IdentityKey, rec.AdmittedAt, &op.Txid, op.Index)
		exists, err := storage.ReadResult(s.db.Has(recipient, nil))
		if err != nil {
			return err
		}
		if !exists {
			batch.Put(recipient, nil)
			return flushIfFull()
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("messagebox lookup: scan primaries: %w", err)
	}
	// The repair can be replayed from the start after any committed batch.
	// Publish completion with the final mutations, after both scans succeed.
	batch.Put(marker, nil)
	if err := flush(); err != nil {
		return fmt.Errorf("messagebox lookup: rebuild recipient index: %w", err)
	}
	s.recipientIndexReady.Store(true)
	return nil
}

// invertedTimeKey renders admittedAt as a fixed-width string such that
// lexicographic (byte) order on the rendered string is descending
// chronological order on admittedAt.
func invertedTimeKey(admittedAt int64) string {
	return fmt.Sprintf("%0*d", mbInvertedTimeWidth, math.MaxInt64-admittedAt)
}

type mbHit struct {
	op   *transaction.Outpoint
	host string
}

// currentRecords returns live (unspent, unevicted) adverts for
// identityKeyLower and, when non-empty, exactHost, newest first, decoding at most limit of them (0 =
// unbounded) and accepting no more than maxBEEFBytes of current atomic BEEF
// bytes (0 = unbounded). A capped lookup reads and measures stored BEEF at
// most once per matching candidate, within the existing candidate limit.
// Newest-first order and the limits come from the index
// KEY's own lexicographic order (mbIndexKey's inverted-time segment),
// not an in-memory sort: scanPrefix already visits keys in ascending
// byte order, which is descending AdmittedAt order by construction, and
// ties resolve by txid then vout ascending — the index key's own
// trailing bytes — "for free", with nothing left to sort afterwards
// (there is no comparator computing Txid.String() repeatedly,
// because there is no comparator).
func (s *MessageBoxLookupService) currentRecords(identityKeyLower, exactHost string, limit int, maxBEEFBytes int64) ([]mbHit, error) {
	if err := s.ensureRecipientIndex(); err != nil {
		return nil, err
	}
	fullPrefix := []byte(mbIDPrefix + identityKeyLower + ":")
	var hits []mbHit
	var beefBytes int64
	var candidates int
	err := scanPrefix(s.db, fullPrefix, func(k, _ []byte) error {
		if limit > 0 {
			candidates++
			if candidates > limit {
				return errMBScanLimitReached
			}
		}
		op, ok := decodeMBIndexOutpoint(k, len(fullPrefix))
		if !ok {
			return nil
		}
		body, err := s.db.Get(itemKey(mbItemPrefix, &op.Txid, op.Index), nil)
		if err != nil {
			return nil // index drift — skip
		}
		var rec messageboxRecord
		if err := json.Unmarshal(body, &rec); err != nil {
			return nil
		}
		if exactHost != "" && rec.Host != exactHost {
			return nil
		}
		if maxBEEFBytes > 0 {
			recordBEEFBytes, ok := s.recordBEEFBytes(&op.Txid)
			if !ok || recordBEEFBytes > maxBEEFBytes-beefBytes {
				return nil
			}
			beefBytes += recordBEEFBytes
		}
		hits = append(hits, mbHit{op: op, host: rec.Host})
		if limit > 0 && len(hits) >= limit {
			return errMBScanLimitReached
		}
		return nil
	})
	if err != nil && !errors.Is(err, errMBScanLimitReached) {
		return nil, fmt.Errorf("messagebox lookup: scan %s: %w", mbIDPrefix, err)
	}
	return hits, nil
}

// recordBEEFBytes measures the atomic encoding of the current stored BEEF.
// Proof ingestion can replace that BEEF after the admission size was recorded.
func (s *MessageBoxLookupService) recordBEEFBytes(txid *chainhash.Hash) (size int64, ok bool) {
	defer func() {
		if recover() != nil {
			size, ok = 0, false
		}
	}()
	body, err := s.db.Get([]byte(mbStoredBEEFPrefix+txid.String()), nil)
	if err != nil {
		return 0, false
	}
	normalized, err := beefnorm.ParseSubject(body, *txid)
	if err != nil {
		return 0, false
	}
	atomic, err := normalized.Beef.AtomicBytes(txid)
	if err != nil {
		return 0, false
	}
	return int64(len(atomic)), true
}

// CurrentHosts returns the raw (un-normalised) host string of the
// newest maxCurrentHostsScan live adverts for identityKeyHex,
// deduplicated after normalisation is NOT done here — qualifyAndNormalise
// (internal/messaging/home.go) normalises and HomeResolver.Resolve
// dedupes by comparing normalised forms, since two raw hosts can
// normalise to the same qualifying host (e.g. differing case or a
// trailing slash) and this package has no dependency on
// internal/messaging to do that itself. This is a native Go side-channel
// for messaging.HomeResolver: it reads the same `lk_messagebox:` index
// this service's own Lookup answers from (the LevelDB handle is the
// single source of truth), skipping the BEEF/output-list round trip the
// external ls_messagebox HTTP contract requires — the Home Rule check
// runs on every message send/forward and would otherwise re-fetch and
// re-decode a transaction per call, and without a bound would re-pay
// O(N) Gets and JSON decodes for an identity holding N live adverts on
// every single message. Returns (nil, nil) for an unknown or
// unadvertised identity.
func (s *MessageBoxLookupService) CurrentHosts(identityKeyHex string) ([]string, error) {
	hits, err := s.currentRecords(strings.ToLower(strings.TrimSpace(identityKeyHex)), "", maxCurrentHostsScan, 0)
	if err != nil {
		return nil, err
	}
	hosts := make([]string, 0, len(hits))
	for _, h := range hits {
		hosts = append(hosts, h.host)
	}
	return hosts, nil
}

// removeOutpoint deletes the record + its identityKey index entry.
func (s *MessageBoxLookupService) removeOutpoint(txid *chainhash.Hash, vout uint32) error {
	legacyKey, err := s.removeLegacyOutpoint(txid, vout)
	if idx := s.publicIndex.Load(); err == nil && idx != nil {
		idx.maintain(func() error { return idx.remove(&transaction.Outpoint{Txid: *txid, Index: vout}, legacyKey) })
	}
	return err
}

func (s *MessageBoxLookupService) removeLegacyOutpoint(txid *chainhash.Hash, vout uint32) ([]byte, error) {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	primary := itemKey(mbItemPrefix, txid, vout)
	body, err := storage.ReadResult(s.db.Get(primary, nil))
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("messagebox lookup: read for remove: %w", err)
	}
	var rec messageboxRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, s.db.Delete(primary, nil)
	}
	key := mbIndexKey(rec.IdentityKey, rec.AdmittedAt, txid, vout)
	batch := new(leveldb.Batch)
	batch.Delete(primary)
	batch.Delete(key)
	if err := s.db.Write(batch, nil); err != nil {
		return nil, fmt.Errorf("messagebox lookup: delete batch: %w", err)
	}
	return key, nil
}

// mbIndexKey produces
// <mbIDPrefix><identityKeyLower>:<invertedTime>:<txid>:<vout>. The
// identity key is already hex (fixed alphabet, no ':'), so unlike
// kvstore's free-text keys it needs no extra hex-escaping layer, and the
// inverted-time segment is fixed-width so decodeMBIndexOutpoint can skip
// it unambiguously.
func mbIndexKey(identityKeyLower string, admittedAt int64, txid *chainhash.Hash, vout uint32) []byte {
	return []byte(mbIDPrefix + identityKeyLower + ":" + invertedTimeKey(admittedAt) + ":" + txid.String() + ":" + strconv.FormatUint(uint64(vout), 10))
}

// decodeMBIndexOutpoint extracts the trailing <txid>:<vout> from an index
// key, given the length of the <mbIDPrefix><identityKeyLower>: portion
// (fullPrefixLen does NOT include the inverted-time segment, which this
// function skips by its known fixed width before applying the original
// txid/vout parse).
func decodeMBIndexOutpoint(key []byte, fullPrefixLen int) (*transaction.Outpoint, bool) {
	if len(key) < fullPrefixLen+mbInvertedTimeWidth+1 {
		return nil, false
	}
	rest := string(key[fullPrefixLen+mbInvertedTimeWidth+1:]) // skip "<invertedTime>:"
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
