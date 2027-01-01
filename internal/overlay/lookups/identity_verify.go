package lookups

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type identityPassKind uint8

const (
	identityPassUnchanged identityPassKind = iota
	identityPassUnreadable
	identityPassUnpaired
	identityPassConverted
	identityPassIndexed
	identityPassRewritten
	identityPassCleared
	identityPassClearRefused
	identityPassWriteRefused
)

type identityPassRecord struct {
	kind     identityPassKind
	withheld identityWithholdCode
}

func (p *identityConversionPass) count(record identityPassRecord, err error) {
	// A refused write still counts if the subsequent withholding write fails.
	if record.kind == identityPassWriteRefused {
		p.writeRefused++
		return
	}
	if err != nil {
		return
	}
	switch record.kind {
	case identityPassUnreadable:
		p.unreadable++
	case identityPassUnpaired:
		p.unpaired++
	case identityPassConverted:
		p.converted++
	case identityPassIndexed:
		p.indexed++
	case identityPassRewritten:
		p.rewritten++
	case identityPassCleared:
		p.cleared++
	case identityPassClearRefused:
		p.clearRefused++
	}
	if record.withheld != "" {
		p.withheld[record.withheld]++
	}
}

func (s *IdentityLookupService) verifyIdentityPrimary(ctx context.Context, op *transaction.Outpoint, first, clearance, hasRevocations bool,
	check func(context.Context, *transaction.Transaction, uint32) (*topics.CheckedIdentity, topics.Verdict)) (identityPassRecord, error) {
	w := s.writer
	var record identityPassRecord
	err := w.applyCleanupChange(ctx, func(rev storage.TopicRevision) error {
		var err error
		record, err = s.verifyIdentityRevision(ctx, op, rev, first, clearance, hasRevocations, check)
		return err
	})
	return record, err
}

func (s *IdentityLookupService) verifyIdentityRevision(ctx context.Context, op *transaction.Outpoint, rev storage.TopicRevision,
	first, clearance, hasRevocations bool, check func(context.Context, *transaction.Transaction, uint32) (*topics.CheckedIdentity, topics.Verdict)) (identityPassRecord, error) {
	state, err := s.writer.store.OutputState(topics.IdentityTopicName, op)
	switch {
	case errors.Is(err, storage.ErrUnreadableOutput):
		return identityPassRecord{kind: identityPassUnreadable}, nil
	case err != nil || state != storage.OutputLive:
		return identityPassRecord{}, err
	}
	read := s.conversion.readTransaction
	if read == nil {
		read = s.writer.store.CompletionTransaction
	}
	tx, err := read(&op.Txid)
	switch {
	case errors.Is(err, storage.ErrUnreadableCompletionBEEF), err == nil && tx == nil:
		return identityPassRecord{kind: identityPassUnreadable}, nil
	case err != nil:
		return identityPassRecord{}, err
	}
	return s.writer.convertPrimary(ctx, storage.TopicPrimary{Outpoint: op, Transaction: tx}, rev, first, clearance, hasRevocations, check)
}
