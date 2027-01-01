package lookups

import (
	"bytes"
	"context"
	"slices"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const identityExaminationLimit = 50_000

var identityNonCurrentSkipped atomic.Uint64       // identity_non_current_skipped
var identitySelectorMismatchSkipped atomic.Uint64 // identity_selector_mismatch_skipped

func readCurrentIdentityRecord(view identityGetter, op *transaction.Outpoint) (*identityRecordV2, error) {
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	body, err := readIdentityValue(view, identityItemPrefix+suffix)
	if err != nil {
		return nil, err
	}
	rec := decodeIdentityRecord(body, suffix).v2
	if rec == nil || rec.Rules != identityRecordRules {
		identityNonCurrentSkipped.Add(1)
		return nil, nil
	}
	return rec, nil
}

func (s *IdentityLookupService) lookupIdentityOutputs(ctx context.Context, q identityQuery) (*lookup.LookupAnswer, error) {
	view, err := s.snapshot()
	if err != nil {
		return nil, storage.WrapReadError(err)
	}
	defer view.Release()

	pager := lookupguard.NewPager(ctx)
	var selected []*transaction.Outpoint
	var matched int64
	take := func(op *transaction.Outpoint) bool {
		matched++
		if matched <= q.offset {
			return false
		}
		if accepted, _ := pager.Take(); accepted {
			selected = append(selected, op)
			lookupguard.RecordPosition(ctx, pager.Position())
		}
		return q.limit > 0 && matched-q.offset == q.limit
	}

	if q.selector == identitySelectOutpoint {
		visible, err := s.matchIdentityCandidate(ctx, view, q, opRow{op: q.outpoint}, nil)
		if err != nil {
			return nil, err
		}
		if visible {
			take(q.outpoint)
		}
		return formulaList(selected), nil
	}

	err = s.scanIdentityQuery(ctx, view, q, pager, take)
	if err != nil {
		return nil, err
	}
	return formulaList(selected), nil
}

type identityQueryScan struct {
	iter      iterator.Iterator
	prefix    string
	certifier string
}

func (q identityQuery) scans(view identitySnapshot) []identityQueryScan {
	var scans []identityQueryScan
	add := func(prefix, certifier string) {
		scans = append(scans, identityQueryScan{view.NewIterator(util.BytesPrefix([]byte(prefix)), nil), prefix, certifier})
	}
	switch q.selector {
	case identitySelectSerial:
		add(identityV2Prefix+"ser:"+identityDigest(q.serial)+":", "")
	case identitySelectSubject:
		add(identityV2Prefix+"sub:"+q.subject+":", "")
	case identitySelectAttributes:
		if q.attributes.userName != "" {
			add(identityAttributePrefix("userName", q.attributes.userName), "")
			break
		}
		if len(q.certifiers) == 0 {
			add(identityV2Prefix+"ord:", "")
			break
		}
		fallthrough
	case identitySelectCertifiers:
		seen := make(map[string]bool, len(q.certifiers))
		for _, key := range q.certifiers {
			if isIdentityRecordKey(key) && !seen[key] {
				add(identityV2Prefix+"crt:"+key+":", key)
				seen[key] = true
			}
		}
	}
	return scans
}

// Each index already orders by descending admitted time and then lexical
// outpoint (including vout 10 before vout 2). Merge by that common suffix.
func (s *IdentityLookupService) scanIdentityQuery(ctx context.Context, view identitySnapshot, q identityQuery, pager *lookupguard.Pager, take func(*transaction.Outpoint) bool) error {
	scans := q.scans(view)
	defer func() {
		for _, scan := range scans {
			scan.iter.Release()
		}
	}()
	for _, scan := range scans {
		scan.iter.Next()
	}
	seen := make(map[transaction.Outpoint]bool)
	var fullChecks int
	for examined := 0; ; examined++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var first *identityQueryScan
		var order []byte
		for i := range scans {
			scan := &scans[i]
			if err := scan.iter.Error(); err != nil {
				return storage.WrapReadError(err)
			}
			if scan.iter.Valid() {
				suffix := scan.iter.Key()[len(scan.prefix):]
				if first == nil || bytes.Compare(suffix, order) < 0 {
					first, order = scan, suffix
				}
			}
		}
		if first == nil {
			return nil
		}
		if examined == identityExaminationLimit {
			if pager.Full() {
				// The iterator still has a candidate, so exhaustion is unproven.
				pager.Cut()
				return nil
			}
			return errIdentityQueryTooBroad
		}

		op, ok := decodeIdentityHashKey(order, 17)
		if !ok {
			identitySelectorMismatchSkipped.Add(1)
		} else {
			matches, err := s.matchIdentityCandidate(ctx, view, q, opRow{op, string(order), first.certifier}, &fullChecks)
			if err != nil {
				return err
			}
			if matches && !seen[*op] {
				if pager.Full() {
					// Only a servable row can extend a full page within the bound.
					pager.Cut()
					return nil
				}
				if first.certifier != "" {
					seen[*op] = true
				}
				if take(op) {
					return nil
				}
			}
		}
		first.iter.Next()
	}
}

type opRow struct {
	op        *transaction.Outpoint
	order     string
	certifier string
}

func (s *IdentityLookupService) matchIdentityCandidate(ctx context.Context, view identitySnapshot, q identityQuery, row opRow, fullChecks *int) (bool, error) {
	rec, err := readCurrentIdentityRecord(view, row.op)
	if err != nil || rec == nil {
		return false, err
	}
	if q.selector != identitySelectOutpoint {
		order, err := identityOrderKey(rec.AdmittedAt, row.op)
		if err != nil || string(order) != row.order ||
			q.selector == identitySelectSerial && rec.SerialNumber != q.serial ||
			q.selector == identitySelectSubject && rec.IdentityKey != q.subject ||
			row.certifier != "" && rec.CertifierKey != row.certifier {
			identitySelectorMismatchSkipped.Add(1)
			return false, nil
		}
	}
	if q.selector == identitySelectSubject && (len(q.types) > 0 && !slices.Contains(q.types, rec.CertType) ||
		len(q.certifiers) > 0 && !slices.Contains(q.certifiers, rec.CertifierKey)) {
		return false, nil
	}
	visibility, err := s.identityVisibility(ctx, view, row.op)
	if err != nil || visibility != identityVisible || q.selector != identitySelectAttributes {
		return visibility == identityVisible, err
	}
	if len(q.certifiers) > 0 && !slices.Contains(q.certifiers, rec.CertifierKey) {
		return false, nil
	}
	return q.attributes.match(ctx, view, row.op, rec, fullChecks)
}
