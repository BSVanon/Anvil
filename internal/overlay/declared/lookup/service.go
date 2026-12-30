package lookup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var _ engine.LookupService = (*LookupService)(nil)

// NewLookupService constructs a service from a declaration already validated
// by declared.Parse. Namespace is node-owned and must be nonempty and NUL-free.
func NewLookupService(declaration *declared.Declaration, db *leveldb.DB, extractor Extractor, options Options) (*LookupService, error) {
	if declaration == nil || db == nil || extractor == nil {
		return nil, errBadEvent
	}
	if options.Namespace == "" || strings.IndexByte(options.Namespace, 0) >= 0 {
		return nil, errBadNamespace
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	namespace := append([]byte(options.Namespace), 0)
	s := &LookupService{
		declaration:   declaration,
		db:            db,
		extractor:     extractor,
		namespace:     namespace,
		primary:       append(bytes.Clone(namespace), 'p', ':'),
		index:         append(bytes.Clone(namespace), 'i', ':'),
		usageKey:      append(bytes.Clone(namespace), 'u'),
		completeKey:   append(bytes.Clone(namespace), 'c'),
		dirtyKey:      append(bytes.Clone(namespace), 'd'),
		pending:       append(bytes.Clone(namespace), 'n', ':'),
		quota:         options.TopicMaxBytes,
		now:           now,
		admissionTime: options.AdmissionTime,
		sidecars:      options.Sidecars,
		storage:       options.Storage,
	}
	if err := s.loadUsage(); err != nil {
		return nil, err
	}
	if err := s.recoverPendingIntent(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *LookupService) loadUsage() error {
	stored, err := storage.ReadResult(s.db.Get(s.usageKey, nil))
	if err == nil && len(stored) == 8 {
		iter := s.db.NewIterator(util.BytesPrefix(s.primary), nil)
		hasRecord := iter.First()
		iterErr := storage.WrapReadError(iter.Error())
		iter.Release()
		if iterErr != nil {
			return iterErr
		}
		if hasRecord {
			s.used = int64(binary.BigEndian.Uint64(stored))
			return nil
		}
	}
	if err != nil && !isNotFound(err) {
		return err
	}
	hadUsageKey := err == nil
	used, err := s.scanUsage()
	if err != nil {
		return err
	}
	s.used = used
	if used == 0 {
		if hadUsageKey {
			if err := s.db.Delete(s.usageKey, nil); err != nil && !isNotFound(err) {
				return err
			}
		}
		return nil
	}
	return s.db.Put(s.usageKey, usageValue(used), nil)
}

func (s *LookupService) scanUsage() (int64, error) {
	return s.scanUsageKeeping(func(_, _ []byte) bool { return true })
}

func (s *LookupService) scanUsageKeeping(keep func(key, value []byte) bool) (int64, error) {
	var used int64
	for _, prefix := range [][]byte{s.primary, s.index} {
		iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
		for iter.Next() {
			if keep(iter.Key(), iter.Value()) {
				used += int64(len(iter.Key()) + len(iter.Value()))
			}
		}
		err := storage.WrapReadError(iter.Error())
		iter.Release()
		if err != nil {
			return 0, err
		}
	}
	return used, nil
}

func usageValue(used int64) []byte {
	var value [8]byte
	binary.BigEndian.PutUint64(value[:], uint64(used))
	return value[:]
}

// New is a short constructor alias.
func New(declaration *declared.Declaration, db *leveldb.DB, extractor Extractor, options Options) (*LookupService, error) {
	return NewLookupService(declaration, db, extractor, options)
}

func (s *LookupService) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if payload == nil || payload.Topic != s.declaration.Manager {
		return nil
	}
	_, tx, txid, err := transaction.ParseBeef(payload.AtomicBEEF)
	if err != nil || tx == nil || txid == nil || int(payload.OutputIndex) >= len(tx.Outputs) {
		return errBadEvent
	}
	boot := overlayctx.IsBootAdmission(ctx)
	trackDamage := tracksCompletionDamage(ctx)
	if boot {
		point := &transaction.Outpoint{Txid: *txid, Index: payload.OutputIndex}
		if err := s.previousDamage(point, trackDamage); err != nil {
			return err
		}
		primary := s.primaryKey(*txid, payload.OutputIndex)
		encoded, err := storage.ReadResult(s.db.Get(primary, nil))
		if err != nil && !isNotFound(err) {
			return err
		}
		if _, valid := decodePrimaryRecord(encoded, primary[len(s.primary):]); valid {
			return nil
		}
	}
	captures, ok, err := s.extractor.Extract(ctx, tx, payload.OutputIndex)
	if err != nil {
		return err
	}
	if !ok {
		return errBadEvent
	}
	var seconds int64
	if boot || s.admissionTime == nil {
		seconds = s.now().UTC().Unix()
	} else {
		outpoint := &transaction.Outpoint{Txid: *txid, Index: payload.OutputIndex}
		seconds, err = s.admissionTime(ctx, payload.Topic, outpoint)
		if err != nil {
			return err
		}
	}
	var attempt *IntentToken
	if token, ok := IntentTokenFromContext(ctx); ok {
		attempt = &token
	}
	return s.storeCapturesForAttempt(txid, payload.OutputIndex, captures, &seconds, attempt, true, trackDamage)
}

// MarkDirty records that storage committed an output whose declared index
// notification did not complete. Only a completed rebuild clears this marker.
func (s *LookupService) MarkDirty() error {
	return s.db.Put(s.dirtyKey, []byte{1}, &opt.WriteOptions{Sync: true})
}

// DeclaredManager identifies the namespace owner to the consistency wrapper.
func (s *LookupService) DeclaredManager() string { return s.declaration.Manager }

// IsComplete reports whether a rebuild finished and no later notification
// marked the index dirty. LookupAll checks the marker's coverage version.
func (s *LookupService) IsComplete() (bool, error) {
	claim := s.beginCompletionClaim()
	dirty, err := s.IsDirty()
	if err != nil || dirty {
		return false, err
	}
	complete, err := storage.ReadResult(s.db.Has(s.completeKey, nil))
	return complete && claim(), err
}

// IsDirty reports whether a live index notification failed after storage
// committed its output.
func (s *LookupService) IsDirty() (bool, error) { return storage.ReadResult(s.db.Has(s.dirtyKey, nil)) }

// MarkComplete records that an empty namespace or a finished rebuild is
// current. It does not clear a dirty marker; rebuild removes that first.
func (s *LookupService) MarkComplete() error {
	return s.db.Put(s.completeKey, []byte{completeCoverageVersion}, &opt.WriteOptions{Sync: true})
}

func (s *LookupService) RetainsSpent() bool { return s.declaration.Admission.SpentInputs == "retain" }

func (s *LookupService) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if payload == nil || payload.Topic != s.declaration.Manager || payload.Outpoint == nil {
		return nil
	}
	if s.RetainsSpent() {
		return nil
	}
	var attempt *IntentToken
	if token, ok := IntentTokenFromContext(ctx); ok {
		attempt = &token
	}
	return s.removeForAttempt(payload.Outpoint, payload.SpendingTxid, attempt, tracksCompletionDamage(ctx))
}

func (s *LookupService) OutputNoLongerRetainedInHistory(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if outpoint == nil || topic != s.declaration.Manager {
		return nil
	}
	var attempt *IntentToken
	if token, ok := IntentTokenFromContext(ctx); ok {
		attempt = &token
	}
	return s.removeForAttempt(outpoint, nil, attempt, tracksCompletionDamage(ctx))
}

func (s *LookupService) OutputEvicted(ctx context.Context, outpoint *transaction.Outpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if outpoint == nil {
		return nil
	}
	return s.remove(outpoint)
}

func (s *LookupService) OutputBlockHeightUpdated(context.Context, *chainhash.Hash, uint32, uint64) error {
	return nil
}

func (s *LookupService) Lookup(ctx context.Context, question *sdklookup.LookupQuestion) (*sdklookup.LookupAnswer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if question == nil || question.Service != s.declaration.Service {
		return nil, errBadService
	}
	if s.sidecars != nil {
		if answer, bound, err := s.sidecarLookup(ctx, question); bound {
			return answer, err
		}
	}
	query, err := s.parseQuery(question.Query)
	if err != nil {
		return nil, err
	}
	selectors, probing, err := s.resolveSelectors(query)
	if err != nil {
		return nil, err
	}
	records, err := s.findRecords(ctx, query, selectors, probing)
	if err != nil {
		return nil, err
	}
	return s.answer(query, records), nil
}

func (s *LookupService) GetDocumentation() string { return s.declaration.Documentation }

func (s *LookupService) GetMetaData() *overlay.MetaData {
	meta := s.declaration.Metadata
	result := &overlay.MetaData{Name: meta.Name, Description: meta.ShortDescription}
	if meta.IconURL != nil {
		result.Icon = *meta.IconURL
	}
	if meta.Version != nil {
		result.Version = *meta.Version
	} else {
		result.Version = s.declaration.Version
	}
	if meta.InformationURL != nil {
		result.InfoUrl = *meta.InformationURL
	}
	return result
}

func isNotFound(err error) bool { return errors.Is(err, leveldb.ErrNotFound) }
