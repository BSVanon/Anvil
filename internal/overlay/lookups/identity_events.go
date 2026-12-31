package lookups

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var (
	errIdentityAdmissionTransient = errors.New("identity admission check interrupted")
	identityReplayWithheld        atomic.Uint64 // identity_replay_withheld
	identityIndexRefused          atomic.Uint64 // identity_index_refused
)

// OutputAdmittedByTopic indexes a freshly admitted identity certificate.
func (s *IdentityLookupService) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if payload == nil || payload.Topic != topics.IdentityTopicName {
		return nil
	}
	tx, txid, err := loadFocusTx(payload.AtomicBEEF)
	if err != nil {
		return fmt.Errorf("identity lookup: %w", err)
	}
	if uint64(payload.OutputIndex) >= uint64(len(tx.Outputs)) {
		return lookupguard.ErrAdmissionVout
	}
	op := &transaction.Outpoint{Txid: *txid, Index: payload.OutputIndex}
	if present, err := hasBootAdmission(ctx, s.db, itemKey(identityItemPrefix, txid, op.Index)); present || err != nil {
		return err
	}
	checked, verdict := topics.CheckIdentityOutput(ctx, tx, op.Index)
	var id string
	if out := tx.Outputs[op.Index]; out != nil && out.LockingScript != nil {
		id, _ = identityRevelationIDFromScript(*out.LockingScript)
	}
	return s.writer.applyEvent(func(rev storage.TopicRevision) error {
		return s.writer.admit(ctx, op, checked, verdict, id, rev)
	})
}

func (w *identityWriter) admit(ctx context.Context, op *transaction.Outpoint, checked *topics.CheckedIdentity, verdict topics.Verdict, id string, rev storage.TopicRevision) error {
	state, err := w.store.OutputState(topics.IdentityTopicName, op)
	if err != nil || state != storage.OutputLive {
		return err
	}
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	code, err := w.replayWithholdCode(suffix, id)
	if err != nil {
		return err
	}
	if code != "" {
		if err := w.withholdLocked(op, code, false, rev); err != nil {
			return err
		}
		identityReplayWithheld.Add(1)
		return nil
	}
	if err := w.requireUnwithheld(suffix); err != nil {
		if errors.Is(err, errIdentityWithheld) {
			return nil
		}
		return err
	}

	switch verdict.Kind {
	case topics.Admit:
		if id == "" {
			code = identityRefused
			break
		}
		return w.writeLiveRecord(op, suffix, identityRecordV2{
			IdentityKey: checked.Subject, CertifierKey: checked.Certifier, CertType: checked.Type,
			SerialNumber: checked.SerialNumber, RevocationOutpoint: checked.RevocationOutpoint,
			Fields: checked.Revealed,
		}, rev, false, false)
	case topics.NotIdentity:
		code = identityNotIdentity
	case topics.Refused:
		code = identityRefused
	default:
		if err := ctx.Err(); err != nil {
			return err
		}
		return errIdentityAdmissionTransient
	}
	if err := w.withholdLocked(op, code, true, rev); err != nil {
		return err
	}
	identityIndexRefused.Add(1)
	return nil
}

func (w *identityWriter) replayWithholdCode(suffix, id string) (identityWithholdCode, error) {
	gone, err := w.get(identityTombstonePrefix + suffix)
	if err != nil {
		return "", err
	}
	if gone != nil {
		return identityReplayedAfterSpend, nil
	}
	if id == "" {
		return "", nil
	}
	rid, err := w.get(identityRIDPrefix + suffix)
	if err != nil {
		return "", err
	}
	if string(rid) != id {
		identityRIDMismatch.Add(1)
	}
	revoked, err := w.get(identityGonePrefix + id)
	if revoked != nil {
		return identityRevelationRevoked, err
	}
	return "", err
}

// OutputEvicted drops serving rows and their storage evidence for a non-live output.
func (s *IdentityLookupService) OutputEvicted(ctx context.Context, op *transaction.Outpoint) error {
	if err := ctx.Err(); err != nil || op == nil {
		return err
	}
	w := s.writer
	return w.applyEvent(func(rev storage.TopicRevision) error {
		state, err := w.store.OutputState(topics.IdentityTopicName, op)
		if err != nil || state == storage.OutputLive {
			return err
		}
		var tombstone *identityTombstone
		if state == storage.OutputSpent {
			tombstone = &identityTombstone{At: time.Now().Unix()}
		}
		return w.removeLocked(op, tombstone, rev, true)
	})
}

// removeOutpoint provides the spend callbacks' serving-row deletion.
func (w *identityWriter) removeOutpoint(op *transaction.Outpoint) error {
	return w.applyEvent(func(rev storage.TopicRevision) error {
		return w.removeLocked(op, nil, rev, false)
	})
}
