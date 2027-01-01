package lookups

import (
	"context"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type HandleCandidate struct {
	Outpoint   transaction.Outpoint
	Subject    string
	AdmittedAt int64
}

type HandleCandidates struct {
	Rows       []HandleCandidate // visible rows, newest first
	Overflow   bool              // another visible row exists
	Incomplete bool              // an examined key or its item was unreadable or mismatched
}

func (s *IdentityLookupService) ExactHandleCandidates(ctx context.Context, certifier, domain, handle string, maxRows int) (HandleCandidates, error) {
	if err := s.checkIdentityEvidence(); err != nil {
		return HandleCandidates{}, err
	}
	if err := ctx.Err(); err != nil {
		return HandleCandidates{}, err
	}
	digest := identityHandleLookupDigest(certifier, domain, handle)
	if digest == "" {
		return HandleCandidates{}, nil
	}
	view, err := s.snapshot()
	if err != nil {
		return HandleCandidates{}, storage.WrapReadError(err)
	}
	defer view.Release()

	ctx = provenance.WithRequester(ctx, provenance.RequesterPublic)
	prefix := identityHandlePrefix + digest + ":"
	iter := view.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	var result HandleCandidates
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return HandleCandidates{}, err
		}
		key := string(iter.Key())
		order, suffix, ok := strings.Cut(key[len(prefix):], ":")
		op, valid := decodeItemKeyOutpoint([]byte(suffix), "")
		if !ok || !isIdentityOrder(order) || !valid || identityEvidenceSuffix(op.Txid, op.Index) != suffix {
			result.Incomplete = true
			continue
		}
		body, err := readIdentityValue(view, identityItemPrefix+suffix)
		if err != nil {
			return HandleCandidates{}, err
		}
		rec := decodeIdentityRecord(body, suffix).v2
		if !matchesIdentityHandleRow(rec, op, digest, key[len(prefix):]) {
			result.Incomplete = true
			continue
		}
		visibility, err := s.identityVisibility(ctx, view, op)
		if err != nil {
			return HandleCandidates{}, err
		}
		if visibility != identityVisible {
			continue
		}
		if len(result.Rows) >= maxRows {
			result.Overflow = true
			break
		}
		result.Rows = append(result.Rows, HandleCandidate{Outpoint: *op, Subject: rec.IdentityKey, AdmittedAt: rec.AdmittedAt})
	}
	if err := iter.Error(); err != nil {
		return HandleCandidates{}, storage.WrapReadError(err)
	}
	return result, nil
}

func matchesIdentityHandleRow(rec *identityRecordV2, op *transaction.Outpoint, digest, row string) bool {
	if rec == nil || identityHandleDigest(*rec) != digest {
		return false
	}
	order, err := identityOrderKey(rec.AdmittedAt, op)
	return err == nil && string(order) == row
}
