package lookups

import (
	"bytes"
	"errors"
	"maps"
	"math"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

var (
	errIdentityWriterDatabase = errors.New("identity writer requires the storage database handle")
	errIdentityWriterEvidence = errors.New("identity writer cannot mutate storage evidence")
	errIdentityWriterRecord   = errors.New("identity writer received an invalid record")
	errIdentityGeneration     = errors.New("identity reverse generation exhausted")
	errIdentityWithheld       = errors.New("identity output is withheld")
)

type identityRevisionConflict struct{}

func (*identityRevisionConflict) Error() string { return "identity topic revision changed" }

type identityOutputNotLive struct {
	state storage.OutputState
	cause error
}

func (*identityOutputNotLive) Error() string   { return "identity output is not live" }
func (e *identityOutputNotLive) Unwrap() error { return e.cause }

// newIdentityOutputNotLive retains the private cause behind a fixed message.
func newIdentityOutputNotLive(state storage.OutputState, cause error) *identityOutputNotLive {
	return &identityOutputNotLive{state: state, cause: cause}
}

type identityWriter struct {
	store               *storage.Storage
	db                  *leveldb.DB
	clock               *identityClock
	cleanupSignal       chan struct{}
	strayRVO            atomic.Uint64
	beforeCleanupVerify func() // test hook, installed before starting the worker
}

// lookupIndexMu protects the registry and each writer's clock.
var identityWriters = make(map[*leveldb.DB]*identityWriter)

func newIdentityWriter(store *storage.Storage, db *leveldb.DB) (*identityWriter, error) {
	if store == nil || !store.UsesDatabase(db) {
		return nil, errIdentityWriterDatabase
	}
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	if writer := identityWriters[db]; writer != nil {
		return writer, nil
	}
	clock, err := seedIdentityClock(db, nil)
	if err != nil {
		return nil, err
	}
	writer := &identityWriter{store: store, db: db, clock: clock, cleanupSignal: make(chan struct{}, 1)}
	identityWriters[db] = writer
	return writer, nil
}

// captureRevision is the entry point for callers with no earlier source read.
// Callers that read storage first carry the revision captured with that read.
func (w *identityWriter) captureRevision() (storage.TopicRevision, error) {
	return w.store.CaptureTopicRevision(topics.IdentityTopicName)
}

// applyEvent keeps the storage read and index decision in one writer section.
// Engine storage can still change independently, so retry a stale batch once.
func (w *identityWriter) applyEvent(change func(storage.TopicRevision) error) error {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()

	var err error
	for range 2 {
		rev, captureErr := w.captureRevision()
		if captureErr != nil {
			return captureErr
		}
		err = change(rev)
		if !errors.As(err, new(*identityRevisionConflict)) {
			return err
		}
	}
	return err
}

func (w *identityWriter) write(op *transaction.Outpoint, rec identityRecordV2, rev storage.TopicRevision, keepTime bool) error {
	return w.writeRecord(op, rec, rev, keepTime, false)
}

func (w *identityWriter) writeRecord(op *transaction.Outpoint, rec identityRecordV2, rev storage.TopicRevision, keepTime, clearing bool) error {
	if op == nil {
		return errIdentityOrderKey
	}
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()

	suffix := string(itemKey("", &op.Txid, op.Index))
	if !clearing {
		if err := w.requireUnwithheld(suffix); err != nil {
			return err
		}
	}
	state, err := w.store.OutputState(topics.IdentityTopicName, op)
	if err != nil || state != storage.OutputLive {
		return newIdentityOutputNotLive(state, err)
	}
	return w.writeLiveRecord(op, suffix, rec, rev, keepTime, clearing, nil)
}

// writeLiveRecord takes a verified live output under lookupIndexMu. A pass supplies the protection read from its captured revision.
func (w *identityWriter) writeLiveRecord(op *transaction.Outpoint, suffix string, rec identityRecordV2, rev storage.TopicRevision, keepTime, clearing bool, protected *bool) error {
	raw, old, reverse, err := w.load(suffix)
	if err != nil {
		return err
	}
	// Stage the clock together with its batch. A failed commit leaves it unchanged.
	clock := &identityClock{value: w.clock.value, now: w.clock.now}
	var clockValue []byte
	switch {
	case keepTime:
		clockValue = clock.observe(rec.AdmittedAt)
	case !clearing && old.kind == identityRecordV2Kind:
		rec.AdmittedAt = old.v2.AdmittedAt
		clockValue = clock.observe(rec.AdmittedAt)
	default:
		rec.AdmittedAt, clockValue, err = clock.next()
		if err != nil {
			return err
		}
	}

	rec.Tiebreak = suffix
	body, omitted, err := encodeIdentityRecord(rec)
	if err != nil {
		return err
	}
	if decodeIdentityRecord(body, suffix).kind != identityRecordV2Kind {
		return errIdentityWriterRecord
	}
	handle := identityHandleDigest(rec)
	if handle != "" {
		if protected == nil {
			value, err := w.store.IsOutputProtected(topics.IdentityTopicName, op)
			if err != nil {
				return err
			}
			protected = &value
		}
		if *protected {
			handle = ""
		}
	}
	keys, err := identityIndexKeys(op, rec, body, handle)
	if err != nil {
		return err
	}
	for _, pair := range omitted {
		keys[identitySideKey(pair.name, suffix)] = []byte(pair.value)
	}

	prior, err := w.previousKeys(op, suffix, old, reverse)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	if clearing {
		batch.Delete([]byte(identityWithheldPrefix + suffix))
		batch.Delete([]byte(identityNotCurrentPrefix + suffix))
	}
	// prior includes the reverse list. Extra keys in the union require repair.
	if !clearing && clock.value == w.clock.value && bytes.Equal(raw, body) &&
		keys.sameKeys(reverse.Keys) && len(prior) == len(reverse.Keys) {
		match, err := w.sameSideValues(omitted, suffix)
		if err != nil {
			return err
		}
		if match {
			match, err = w.allKeysPresent(keys)
			if err != nil {
				return err
			}
		}
		if match {
			return w.commit(rev, batch)
		}
	}
	if reverse.Gen == math.MaxUint64 {
		return errIdentityGeneration
	}

	for key := range prior {
		if _, kept := keys[key]; !kept {
			batch.Delete([]byte(key))
		}
	}
	for key, value := range keys {
		batch.Put([]byte(key), value)
	}
	reverseBody, err := marshalIdentityJSON(identityReverse{Keys: keys.sorted(), Gen: reverse.Gen + 1})
	if err != nil {
		return err
	}
	batch.Put([]byte(identityReversePrefix+suffix), reverseBody)
	batch.Put([]byte(identityClockKey), clockValue)
	if err := w.commit(rev, batch); err != nil {
		return err
	}
	w.clock = clock
	return nil
}

func (w *identityWriter) load(suffix string) ([]byte, identityRecordRead, identityReverse, error) {
	reverse, err := w.get(identityReversePrefix + suffix)
	if err != nil {
		return nil, identityRecordRead{}, identityReverse{}, err
	}
	item, err := w.get(identityItemPrefix + suffix)
	if err != nil {
		return nil, identityRecordRead{}, identityReverse{}, err
	}
	return item, decodeIdentityRecord(item, suffix), decodeIdentityReverse(reverse, suffix), nil
}

// previousKeys combines the validated reverse list with every key derivable
// from the item and its named side values.
func (w *identityWriter) previousKeys(op *transaction.Outpoint, suffix string, old identityRecordRead, reverse identityReverse) (identityKeySet, error) {
	keys := make(identityKeySet, len(reverse.Keys))
	switch old.kind {
	case identityRecordV1Kind:
		keys.addV1(op, old.v1.IdentityKey, old.v1.CertifierKey)
	case identityRecordV2Kind:
		rec, err := w.identityRecordWithSideFields(*old.v2)
		if err != nil {
			return nil, err
		}
		derived, err := identityIndexKeys(op, rec, nil, identityHandleDigest(rec))
		if err != nil {
			return nil, err
		}
		maps.Copy(keys, derived)
		for _, name := range rec.FieldsOmitted {
			keys[identitySideKey(name, suffix)] = nil
		}
	}
	for _, key := range reverse.Keys {
		keys[key] = nil
	}
	return keys, nil
}

func (w *identityWriter) identityRecordWithSideFields(rec identityRecordV2) (identityRecordV2, error) {
	rec.Fields = maps.Clone(rec.Fields)
	for _, name := range rec.FieldsOmitted {
		value, err := w.get(identitySideKey(name, rec.Tiebreak))
		if err != nil {
			return identityRecordV2{}, err
		}
		if value != nil {
			rec.Fields[name] = string(value)
		}
	}
	return rec, nil
}

func (w *identityWriter) get(key string) ([]byte, error) {
	return readIdentityValue(w.db, key)
}

func (w *identityWriter) sameSideValues(omitted []identityOmittedField, suffix string) (bool, error) {
	for _, pair := range omitted {
		value, err := w.get(identitySideKey(pair.name, suffix))
		if err != nil || value == nil || string(value) != pair.value {
			return false, err
		}
	}
	return true, nil
}

func (w *identityWriter) allKeysPresent(keys identityKeySet) (bool, error) {
	for key := range keys {
		present, err := w.db.Has([]byte(key), nil)
		if err != nil || !present {
			return storage.ReadResult(false, err)
		}
	}
	return true, nil
}

func (w *identityWriter) commit(rev storage.TopicRevision, batch *leveldb.Batch) error {
	return w.commitWithEvidenceCleanup(rev, batch, nil, false)
}

func (w *identityWriter) commitWithEvidenceCleanup(rev storage.TopicRevision, batch *leveldb.Batch, op *transaction.Outpoint, requireRevoked bool) error {
	if err := guardIdentityEvidence(batch); err != nil {
		return err
	}
	var corruptRID bool
	if op != nil {
		var err error
		corruptRID, err = w.appendEvidenceDeletes(batch, op, requireRevoked)
		if err != nil {
			return err
		}
	}
	if err := w.commitRevision(rev, batch); err != nil {
		return err
	}
	if corruptRID {
		identityRIDMismatch.Add(1)
	}
	return nil
}

func (w *identityWriter) commitRevision(rev storage.TopicRevision, batch *leveldb.Batch) error {
	committed, err := w.store.CommitIfRevision(topics.IdentityTopicName, rev, batch)
	if err != nil {
		return err
	}
	if !committed {
		return &identityRevisionConflict{}
	}
	return nil
}

func guardIdentityEvidence(batch *leveldb.Batch) error {
	var evidence identityEvidenceBatch
	if err := batch.Replay(&evidence); err != nil {
		return err
	}
	if evidence.found {
		return errIdentityWriterEvidence
	}
	return nil
}

type identityEvidenceBatch struct{ found bool }

func (b *identityEvidenceBatch) Put(key, _ []byte) { b.Delete(key) }
func (b *identityEvidenceBatch) Delete(key []byte) {
	name := string(key)
	b.found = b.found || strings.HasPrefix(name, identityRIDPrefix) || strings.HasPrefix(name, identityRVOPrefix) ||
		strings.HasPrefix(name, identityGonePrefix) || strings.HasPrefix(name, identityPendingPrefix)
}

// deleteStaleIdentityV1Row deletes just the specified canonical v1 row. It is
// called under lookupIndexMu and rechecks the current row and item.
func (w *identityWriter) deleteStaleIdentityV1Row(op *transaction.Outpoint, key string, rev storage.TopicRevision) (bool, error) {
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	prefix := identityKeyIndexPrefix
	if strings.HasPrefix(key, identityCertIndexPrefix) {
		prefix = identityCertIndexPrefix
	}
	if !strings.HasPrefix(key, prefix) || !isIdentityServingKey(key, suffix) {
		return false, nil
	}
	row, err := w.get(key)
	if err != nil || row == nil {
		return false, err
	}
	item, err := w.get(identityItemPrefix + suffix)
	if err != nil {
		return false, err
	}
	keys := identityV1Keys(op, decodeIdentityRecord(item, suffix))
	if _, matches := keys[key]; matches {
		return false, nil
	}
	batch := new(leveldb.Batch)
	batch.Delete([]byte(key))
	err = w.commit(rev, batch)
	return err == nil, err
}

func identityV1Keys(op *transaction.Outpoint, decoded identityRecordRead) identityKeySet {
	keys := make(identityKeySet, 2)
	switch decoded.kind {
	case identityRecordV1Kind:
		keys.addV1(op, decoded.v1.IdentityKey, decoded.v1.CertifierKey)
	case identityRecordV2Kind:
		keys.addV1(op, decoded.v2.IdentityKey, decoded.v2.CertifierKey)
	}
	return keys
}
