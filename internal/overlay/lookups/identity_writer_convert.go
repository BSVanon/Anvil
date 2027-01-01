package lookups

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// The writer owns both mark reads. No source check runs in these sections.
func (w *identityWriter) prepareIdentityConversion(ctx context.Context, op *transaction.Outpoint, suffix, id string,
	rev storage.TopicRevision, clearance, protected bool) (bool, identityPassRecord, error) {
	paired, _, err := readPairedIdentityRID(suffix, w.get)
	if err != nil || paired == "" {
		return false, identityPassRecord{kind: identityPassUnpaired}, err
	}
	code, withheld, err := w.readWithheld(suffix)
	if err != nil {
		return false, identityPassRecord{}, err
	}
	if withheld {
		clear, err := w.identityMayClear(suffix, code, clearance)
		return clear, identityPassRecord{}, err
	}
	replay, err := w.replayWithholdCode(suffix, id)
	if err != nil {
		return false, identityPassRecord{}, err
	}
	if replay != "" {
		err = w.admitLive(ctx, op, nil, topics.Verdict{Kind: topics.Transient}, id, rev, nil, &protected)
		return false, identityPassRecord{withheld: replay}, err
	}
	_, item, reverse, err := w.load(suffix)
	if err != nil || item.v2 == nil || item.v2.Rules != identityRecordRules {
		return err == nil, identityPassRecord{}, err
	}
	exact, err := w.currentIdentityKeysExact(op, *item.v2, reverse, protected)
	return !exact, identityPassRecord{}, err
}

func (w *identityWriter) identityMayClear(suffix string, code identityWithholdCode, clearance bool) (bool, error) {
	if !clearance || (code != identityNotIdentity && code != identityRefused) {
		return false, nil
	}
	nc, err := w.get(identityNotCurrentPrefix + suffix)
	return nc != nil && decodeIdentityNotCurrent(nc), err
}

func (w *identityWriter) finishIdentityConversion(ctx context.Context, op *transaction.Outpoint, suffix, id string,
	rev storage.TopicRevision, checked *topics.CheckedIdentity, verdict topics.Verdict, first, clearance, protected bool) (identityPassRecord, error) {
	paired, _, err := readPairedIdentityRID(suffix, w.get)
	if err != nil || paired == "" {
		return identityPassRecord{}, err
	}
	code, withheld, err := w.readWithheld(suffix)
	if err != nil {
		return identityPassRecord{}, err
	}
	replay, err := w.replayWithholdCode(suffix, id)
	if err != nil {
		return identityPassRecord{}, err
	}
	if withheld {
		clear, err := w.identityMayClear(suffix, code, clearance)
		if err != nil || !clear || verdict.Kind != topics.Admit || id == "" {
			return identityPassRecord{}, err
		}
		if replay != "" {
			return identityPassRecord{kind: identityPassClearRefused}, nil
		}
		if err := w.writeLiveRecord(op, suffix, checkedIdentityRecord(checked), rev, false, true, &protected); err != nil {
			return w.handleIdentityConversionWriteRefusal(op, rev, true, err)
		}
		return identityPassRecord{kind: identityPassCleared}, nil
	}

	_, item, _, err := w.load(suffix)
	if err != nil {
		return identityPassRecord{}, err
	}
	var admittedAt *int64
	legacyTimeValid := item.v1 != nil && item.v1.AdmittedAt >= 0
	if first && legacyTimeValid {
		admittedAt = &item.v1.AdmittedAt
	}
	if err := w.admitLive(ctx, op, checked, verdict, id, rev, admittedAt, &protected); err != nil {
		return w.handleIdentityConversionWriteRefusal(op, rev, false, err)
	}
	switch {
	case replay != "":
		return identityPassRecord{withheld: replay}, nil
	case verdict.Kind == topics.NotIdentity:
		return identityPassRecord{withheld: identityNotIdentity}, nil
	case verdict.Kind == topics.Refused || id == "":
		return identityPassRecord{withheld: identityRefused}, nil
	case legacyTimeValid:
		return identityPassRecord{kind: identityPassConverted}, nil
	case item.v2 != nil:
		return identityPassRecord{kind: identityPassRewritten}, nil
	default:
		return identityPassRecord{kind: identityPassIndexed}, nil
	}
}

func (w *identityWriter) handleIdentityConversionWriteRefusal(op *transaction.Outpoint, rev storage.TopicRevision,
	alreadyWithheld bool, err error) (identityPassRecord, error) {
	switch {
	case errors.Is(err, errIdentityWriterRecord), errors.Is(err, errIdentityRecordTooLarge), errors.Is(err, errIdentityOrderKey),
		errors.Is(err, errIdentityGeneration), errors.Is(err, errIdentityClockExhausted):
	default:
		return identityPassRecord{}, err
	}
	record := identityPassRecord{kind: identityPassWriteRefused}
	if alreadyWithheld {
		return record, nil
	}
	// Only admission-rule refusals create nc marks for later clearance.
	return record, w.withholdLocked(op, identityRefused, false, rev)
}

func (w *identityWriter) currentIdentityKeysExact(op *transaction.Outpoint, rec identityRecordV2, reverse identityReverse, protected bool) (bool, error) {
	// Only the source can recover fields whose names did not fit in the item.
	if rec.FieldsOmittedTruncated {
		return false, nil
	}
	suffix := rec.Tiebreak
	full, err := w.identityRecordWithSideFields(rec)
	if err != nil {
		return false, err
	}
	var handle string
	if !protected {
		handle = identityHandleDigest(full)
	}
	keys, err := identityIndexKeys(op, full, nil, handle)
	if err != nil {
		return false, err
	}
	for _, name := range rec.FieldsOmitted {
		if _, ok := full.Fields[name]; !ok {
			return false, nil
		}
		keys[identitySideKey(name, suffix)] = nil
	}
	if !keys.sameKeys(reverse.Keys) {
		return false, nil
	}
	return w.allKeysPresent(keys)
}

func (w *identityWriter) commitIdentityConversion(ctx context.Context) error {
	return w.applyCleanupChange(ctx, func(rev storage.TopicRevision) error {
		lookupIndexMu.Lock()
		defer lookupIndexMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		body, err := marshalIdentityJSON(identityConversionMarker{Rules: identityRecordRules, At: time.Now().Unix()})
		if err != nil {
			return err
		}
		batch := new(leveldb.Batch)
		batch.Put([]byte(identityConvertedKey), body)
		return w.commit(rev, batch)
	})
}
