package lookup

import (
	"bytes"
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var _ lookupguard.CompleteService = (*LookupService)(nil)

// IndexGeneration changes after a successful primary index mutation.
func (s *LookupService) IndexGeneration() uint64 { return s.generation.Load() }

func (s *LookupService) LookupAll(ctx context.Context, question *sdklookup.LookupQuestion) ([]sdklookup.LookupFormula, int, bool, error) {
	if ctx.Err() != nil || question == nil || question.Service != s.declaration.Service {
		return nil, 0, false, lookupguard.ErrIncomplete
	}
	if s.sidecars.HasLookupBinding(question.Service) {
		return nil, 0, false, lookupguard.ErrCompleteUnsupported
	}
	query, err := s.parseLookupQuery(question.Query, true)
	if err != nil {
		return nil, 0, false, err
	}
	selectors, probing, err := s.resolveSelectors(query)
	if err != nil {
		return nil, 0, false, err
	}
	settledAtEmission := s.beginCompletionClaim()
	view, err := s.db.GetSnapshot()
	if err != nil {
		return nil, 0, false, lookupguard.ErrIncomplete
	}
	defer view.Release()
	settled := s.snapshotSettled(view)
	cutoff := s.now().UTC().Unix()
	var records []matchedRecord
	if probing {
		records, err = s.completeProbes(ctx, view, selectors, cutoff)
	} else {
		records, err = s.completeScan(ctx, view, selectors, cutoff)
	}
	if err != nil {
		if refusal, ok := err.(*Error); ok && refusal.Code == CodeQueryTooBroad {
			return nil, 0, false, refusal
		}
		return nil, 0, false, lookupguard.ErrIncomplete
	}
	s.sortRecords(records, query.order)
	formulas := make([]sdklookup.LookupFormula, 0, len(records))
	for _, record := range records {
		if ctx.Err() != nil {
			return nil, 0, false, lookupguard.ErrIncomplete
		}
		outpoint, ok := primaryOutpoint(record.primary)
		if !ok {
			return nil, 0, false, lookupguard.ErrIncomplete
		}
		formulas = append(formulas, sdklookup.LookupFormula{Outpoint: outpoint})
	}
	if ctx.Err() != nil {
		return nil, 0, false, lookupguard.ErrIncomplete
	}
	return formulas, len(formulas), settled && settledAtEmission(), nil
}

func (s *LookupService) snapshotSettled(view *leveldb.Snapshot) bool {
	dirty, err := view.Has(s.dirtyKey, nil)
	if dirty || err != nil {
		return false
	}
	current, err := s.hasCurrentCoverage(view)
	if err != nil || !current {
		return false
	}
	iter := view.NewIterator(util.BytesPrefix(s.pending), nil)
	defer iter.Release()
	return !iter.First() && iter.Error() == nil
}

// HasCurrentCoverage checks the completion version independently of dirty and
// pending state. Boot uses it to identify namespaces that need a rebuild.
func (s *LookupService) HasCurrentCoverage() (bool, error) {
	claim := s.beginCompletionClaim()
	current, err := s.hasCurrentCoverage(s.db)
	return current && claim(), err
}

// HasCoverageMarker reports whether the namespace rebuild persisted coverage.
// Boot uses this to diagnose rebuild failures independently of engine debt.
func (s *LookupService) HasCoverageMarker() (bool, error) {
	return s.hasCurrentCoverage(s.db)
}

func (s *LookupService) beginCompletionClaim() func() bool {
	source, _ := s.storage.(overlayctx.CompletionClaims)
	return overlayctx.BeginCompletionClaim(source, s.declaration.Manager)
}

func (s *LookupService) hasCurrentCoverage(reader interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}) (bool, error) {
	completion, err := storage.ReadResult(reader.Get(s.completeKey, nil))
	if isNotFound(err) {
		return false, nil
	}
	return bytes.Equal(completion, []byte{completeCoverageVersion}), err
}

func decodeCompleteRecord(encoded, primary []byte) (matchedRecord, error) {
	outpoint, ok := primaryOutpoint(primary)
	if !ok || !bytes.Equal(primary, declared.PrimaryKey(outpoint.Txid, outpoint.Index)) {
		return matchedRecord{}, errBadStore
	}
	encoded = bytes.TrimSpace(encoded)
	if len(encoded) == 0 || encoded[0] != '{' {
		return matchedRecord{}, errBadStore
	}
	record, ok := decodeRecord(encoded)
	if !ok {
		return matchedRecord{}, errBadStore
	}
	return matchedRecord{primary: bytes.Clone(primary), record: record}, nil
}

func (s *LookupService) completeScan(ctx context.Context, view *leveldb.Snapshot, selectors []resolvedSelector, cutoff int64) ([]matchedRecord, error) {
	iter := view.NewIterator(util.BytesPrefix(s.primary), nil)
	defer iter.Release()
	var records []matchedRecord
	candidates := 0
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidates++
		if candidates > maxCandidates {
			return nil, queryTooBroad()
		}
		record, err := decodeCompleteRecord(iter.Value(), iter.Key()[len(s.primary):])
		if err != nil {
			return nil, err
		}
		if s.recordMatches(record.record, record.primary, selectors) && !s.expiredAt(record.record, cutoff) {
			records = append(records, record)
		}
	}
	return records, iter.Error()
}

func (s *LookupService) completeProbes(ctx context.Context, view *leveldb.Snapshot, selectors []resolvedSelector, cutoff int64) ([]matchedRecord, error) {
	budget := candidateBudget{seen: make(map[string]struct{}), onFetch: s.testCandidateFetched}
	loaded := make(map[string]matchedRecord)
	load := func(primary []byte) (matchedRecord, error) {
		if record, ok := loaded[string(primary)]; ok {
			return record, nil
		}
		encoded, err := view.Get(primary, nil)
		if isNotFound(err) {
			loaded[string(primary)] = matchedRecord{}
			return matchedRecord{}, nil
		}
		if err != nil {
			return matchedRecord{}, err
		}
		record, err := decodeCompleteRecord(encoded, primary[len(s.primary):])
		if err == nil {
			loaded[string(primary)] = record
		}
		return record, err
	}

	candidates, err := s.combineCandidates(selectors, &budget, func(selector resolvedSelector, budget *candidateBudget) (map[string][]byte, error) {
		return s.completeProbeIndex(ctx, view, selector, budget, load)
	})
	if err != nil {
		return nil, err
	}
	records := make([]matchedRecord, 0, len(candidates))
	for _, primary := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record, err := load(primary)
		if err != nil {
			return nil, err
		}
		if record.primary != nil && s.recordMatches(record.record, record.primary, selectors) && !s.expiredAt(record.record, cutoff) {
			records = append(records, record)
		}
	}
	return records, nil
}

func (s *LookupService) completeProbeIndex(ctx context.Context, view *leveldb.Snapshot, selector resolvedSelector, budget *candidateBudget,
	load func([]byte) (matchedRecord, error),
) (map[string][]byte, error) {
	var result map[string][]byte
	for _, key := range selector.keys {
		one, err := s.scanCompleteLinks(ctx, view, selector.index.Name, key, budget, load)
		if err != nil {
			return nil, err
		}
		result = combineIndexProbes(result, one, selector.multi)
	}
	return result, nil
}

func (s *LookupService) scanCompleteLinks(ctx context.Context, view *leveldb.Snapshot, index string, key []byte, budget *candidateBudget,
	load func([]byte) (matchedRecord, error),
) (map[string][]byte, error) {
	prefix := s.secondaryPrefix(index, key)
	iter := view.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	matches := make(map[string][]byte)
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		primary := iter.Value()
		if !bytes.HasPrefix(primary, s.primary) || !bytes.Equal(iter.Key()[len(prefix):], primary) {
			return nil, errBadStore
		}
		suffix := primary[len(s.primary):]
		outpoint, valid := primaryOutpoint(suffix)
		if !valid || !bytes.Equal(suffix, declared.PrimaryKey(outpoint.Txid, outpoint.Index)) {
			return nil, errBadStore
		}
		if err := budget.fetched(primary); err != nil {
			return nil, err
		}
		record, err := load(primary)
		if err != nil {
			return nil, err
		}
		if record.primary == nil {
			continue
		}
		if !recordHasIndex(record.record, index, key) {
			return nil, errBadStore
		}
		matches[string(primary)] = bytes.Clone(primary)
	}
	return matches, iter.Error()
}

func recordHasIndex(record storedRecord, name string, key []byte) bool {
	for _, index := range record.Indexes {
		if index.Name == name && bytes.Equal(index.Key, key) {
			return true
		}
	}
	return false
}
