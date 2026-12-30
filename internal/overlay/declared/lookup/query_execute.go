package lookup

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type matchedRecord struct {
	primary []byte
	record  storedRecord
}

func (s *LookupService) findRecords(ctx context.Context, query parsedQuery, selectors []resolvedSelector, probing bool) ([]matchedRecord, error) {
	if !probing && query.order == "primary_key" {
		return s.scanPrimary(ctx, query, selectors, true)
	}
	var records []matchedRecord
	if probing {
		candidates, err := s.probeCandidates(selectors)
		if err != nil {
			return nil, err
		}
		for _, primary := range candidates {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			encoded, err := s.db.Get(primary, nil)
			if err != nil {
				if isNotFound(err) {
					continue
				}
				return nil, err
			}
			record, ok := decodePrimaryRecord(encoded, primary[len(s.primary):])
			if !ok || !s.recordMatches(record, primary[len(s.primary):], selectors) || s.expired(record) {
				continue
			}
			records = append(records, matchedRecord{primary: bytes.Clone(primary[len(s.primary):]), record: record})
		}
	} else {
		var err error
		records, err = s.scanPrimary(ctx, query, selectors, false)
		if err != nil {
			return nil, err
		}
	}
	s.sortRecords(records, query.order)
	return records, nil
}

func (s *LookupService) scanPrimary(ctx context.Context, query parsedQuery, selectors []resolvedSelector, stopAtPage bool) ([]matchedRecord, error) {
	target := uint64(peerhygiene.MaxLookupOutputs)
	if s.declaration.Lookup.Paging != nil {
		if query.offset > ^uint64(0)-query.limit {
			target = ^uint64(0)
		} else {
			target = query.offset + query.limit
		}
	}
	if stopAtPage && target == 0 {
		return nil, nil
	}
	iter := s.db.NewIterator(util.BytesPrefix(s.primary), nil)
	defer iter.Release()
	records := make([]matchedRecord, 0)
	candidates := 0
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidates++
		if candidates > maxCandidates {
			return nil, queryTooBroad()
		}
		primary := iter.Key()[len(s.primary):]
		record, ok := decodePrimaryRecord(iter.Value(), primary)
		if !ok || !s.recordMatches(record, primary, selectors) || s.expired(record) {
			continue
		}
		records = append(records, matchedRecord{primary: bytes.Clone(primary), record: record})
		if stopAtPage && uint64(len(records)) >= target {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return records, nil
}

type candidateBudget struct {
	seen    map[string]struct{}
	onFetch func()
}

func (b *candidateBudget) fetched(primary []byte) error {
	id := string(primary)
	if _, duplicate := b.seen[id]; duplicate {
		return nil
	}
	if b.onFetch != nil {
		b.onFetch()
	}
	if len(b.seen) == maxCandidates {
		return queryTooBroad()
	}
	b.seen[id] = struct{}{}
	return nil
}

func (s *LookupService) probeCandidates(selectors []resolvedSelector) (map[string][]byte, error) {
	budget := candidateBudget{seen: make(map[string]struct{}), onFetch: s.testCandidateFetched}
	return s.combineCandidates(selectors, &budget, s.probeIndex)
}

func (s *LookupService) combineCandidates(selectors []resolvedSelector, budget *candidateBudget,
	probe func(resolvedSelector, *candidateBudget) (map[string][]byte, error),
) (map[string][]byte, error) {
	var combined map[string][]byte
	for _, selector := range selectors {
		if selector.selector.Match != "exact" {
			continue
		}
		set := make(map[string][]byte)
		if selector.selector.Outpoint != nil {
			if selector.outpoint != nil {
				primary := append(bytes.Clone(s.primary), selector.outpoint...)
				if err := budget.fetched(primary); err != nil {
					return nil, err
				}
				set[string(primary)] = primary
			}
		} else {
			var err error
			set, err = probe(selector, budget)
			if err != nil {
				return nil, err
			}
		}
		if combined == nil {
			combined = set
		} else {
			combined = intersectPrimarySets(combined, set)
		}
	}
	if combined == nil {
		combined = make(map[string][]byte)
	}
	return combined, nil
}

func (s *LookupService) probeIndex(selector resolvedSelector, budget *candidateBudget) (map[string][]byte, error) {
	var result map[string][]byte
	for _, key := range selector.keys {
		one := make(map[string][]byte)
		iter := s.db.NewIterator(util.BytesPrefix(s.secondaryPrefix(selector.index.Name, key)), nil)
		for iter.Next() {
			if err := budget.fetched(iter.Value()); err != nil {
				iter.Release()
				return nil, err
			}
			primary := bytes.Clone(iter.Value())
			one[string(primary)] = primary
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return nil, err
		}
		result = combineIndexProbes(result, one, selector.multi)
	}
	if result == nil {
		result = make(map[string][]byte)
	}
	return result, nil
}

func combineIndexProbes(result, one map[string][]byte, multi string) map[string][]byte {
	if result == nil {
		return one
	}
	if multi == "all" {
		return intersectPrimarySets(result, one)
	}
	for id, primary := range one {
		result[id] = primary
	}
	return result
}

func intersectPrimarySets(left, right map[string][]byte) map[string][]byte {
	result := make(map[string][]byte)
	for id, primary := range left {
		if _, exists := right[id]; exists {
			result[id] = primary
		}
	}
	return result
}

func (s *LookupService) recordMatches(record storedRecord, primary []byte, selectors []resolvedSelector) bool {
	for _, selector := range selectors {
		if selector.selector.Outpoint != nil {
			if selector.outpoint == nil || !bytes.Equal(primary, selector.outpoint) {
				return false
			}
			continue
		}
		if selector.selector.Match != "unicode_equal_fold" {
			continue
		}
		stored, ok := indexValue(record, selector.index.Name)
		if !ok || len(stored) < 2 || len(selector.foldKey) < 2 ||
			!strings.EqualFold(string(stored[2:]), string(selector.foldKey[2:])) {
			return false
		}
	}
	return true
}

func (s *LookupService) expired(record storedRecord) bool {
	policy := s.declaration.Lookup.HideExpired
	if policy == nil {
		return false
	}
	value, present := captureValue(record, policy.Capture)
	return present && expiredValueAt(value, s.now().UTC().Unix())
}

func (s *LookupService) expiredAt(record storedRecord, now int64) bool {
	policy := s.declaration.Lookup.HideExpired
	if policy == nil {
		return false
	}
	value, present := captureValue(record, policy.Capture)
	return present && expiredValueAt(value, now)
}

func expiredValueAt(value declared.ConvertedValue, now int64) bool {
	if value.Int != nil {
		return *value.Int <= now
	}
	if value.Uint != nil {
		return *value.Uint <= uint64(now)
	}
	if value.Type == "uint_text" {
		expiry, err := strconv.ParseUint(value.Text, 10, 64)
		return err == nil && expiry <= uint64(now)
	}
	return false
}

func (s *LookupService) answer(query parsedQuery, records []matchedRecord) *sdklookup.LookupAnswer {
	start, end := uint64(0), uint64(len(records))
	if s.declaration.Lookup.Paging != nil {
		start = min(query.offset, end)
		end = min(start+min(query.limit, end-start), end)
	} else if end > peerhygiene.MaxLookupOutputs {
		end = peerhygiene.MaxLookupOutputs
	}
	formulas := make([]sdklookup.LookupFormula, 0, end-start)
	var answerBytes int64
	for _, record := range records[start:end] {
		outpoint, ok := primaryOutpoint(record.primary)
		if !ok {
			continue
		}
		encoded, _ := json.Marshal(struct {
			Txid string `json:"txid"`
			Vout uint32 `json:"vout"`
		}{Txid: outpoint.Txid.String(), Vout: outpoint.Index})
		if answerBytes+int64(len(encoded)) > peerhygiene.MaxLookupResponseBytes {
			break
		}
		answerBytes += int64(len(encoded))
		formulas = append(formulas, sdklookup.LookupFormula{Outpoint: outpoint})
	}
	return &sdklookup.LookupAnswer{Type: sdklookup.AnswerTypeFormula, Formulas: formulas}
}

func primaryOutpoint(primary []byte) (*transaction.Outpoint, bool) {
	if len(primary) < 66 || primary[64] != ':' {
		return nil, false
	}
	txid, err := chainhash.NewHashFromHex(string(primary[:64]))
	if err != nil {
		return nil, false
	}
	vout, err := strconv.ParseUint(string(primary[65:]), 10, 32)
	if err != nil {
		return nil, false
	}
	return &transaction.Outpoint{Txid: *txid, Index: uint32(vout)}, true
}

func (s *LookupService) sortRecords(records []matchedRecord, mode string) {
	sort.Slice(records, func(i, j int) bool { return s.recordLess(records[i], records[j], mode) })
}

func (s *LookupService) recordLess(a, b matchedRecord, mode string) bool {
	switch mode {
	case "primary_key":
		return bytes.Compare(a.primary, b.primary) < 0
	case "admitted_asc", "admitted_desc":
		if a.record.AdmittedAt == nil || b.record.AdmittedAt == nil {
			if a.record.AdmittedAt == nil && b.record.AdmittedAt != nil {
				return false
			}
			if a.record.AdmittedAt != nil && b.record.AdmittedAt == nil {
				return true
			}
		} else if *a.record.AdmittedAt != *b.record.AdmittedAt {
			if mode == "admitted_asc" {
				return *a.record.AdmittedAt < *b.record.AdmittedAt
			}
			return *a.record.AdmittedAt > *b.record.AdmittedAt
		}
	case "index":
		name := *s.declaration.Lookup.Order.Index
		left, leftOK := indexValue(a.record, name)
		right, rightOK := indexValue(b.record, name)
		if leftOK != rightOK {
			return leftOK
		}
		if comparison := bytes.Compare(left, right); comparison != 0 {
			return comparison < 0
		}
	}
	return tieLess(a.primary, b.primary, s.declaration.Lookup.Order.Tie)
}

func tieLess(a, b []byte, tie string) bool {
	if tie == "primary_key_lex" {
		return bytes.Compare(a, b) < 0
	}
	left, leftOK := primaryOutpoint(a)
	right, rightOK := primaryOutpoint(b)
	if !leftOK || !rightOK || left.Txid != right.Txid {
		return bytes.Compare(a[:min(len(a), 64)], b[:min(len(b), 64)]) < 0
	}
	return left.Index < right.Index
}
