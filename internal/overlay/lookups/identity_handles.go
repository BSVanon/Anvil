package lookups

import (
	"context"
	"errors"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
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
	Incomplete bool              // unusable evidence or the private row cap was reached
	Truncated  bool              // the public-hidden row cap was reached
}

func (s *IdentityLookupService) ExactHandleCandidates(ctx context.Context, certifier, domain, handle string, maxRows int) (HandleCandidates, error) {
	if err := s.checkIdentityEvidence(); err != nil {
		return HandleCandidates{}, err
	}
	if err := ctx.Err(); err != nil {
		return HandleCandidates{}, err
	}
	if identityHandleLookupDigest(certifier, domain, handle) == "" {
		return HandleCandidates{}, nil
	}
	view, err := s.snapshot()
	if err != nil {
		return HandleCandidates{}, storage.WrapReadError(err)
	}
	defer view.Release()
	return s.ExactHandleCandidatesAt(ctx, view, certifier, domain, handle, maxRows)
}

// ExactHandleCandidatesAt scans the public candidate index in the caller's snapshot.
func (s *IdentityLookupService) ExactHandleCandidatesAt(ctx context.Context, view identitySnapshot, certifier, domain, handle string, maxRows int) (HandleCandidates, error) {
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
	prefix := identityHandlePrefix + digest + ":"
	iter := view.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	var result HandleCandidates
	var incomplete, private, publicHidden int
	for iter.Next() {
		if err := s.checkIdentityEvidence(); err != nil {
			return HandleCandidates{}, err
		}
		if err := ctx.Err(); err != nil {
			return HandleCandidates{}, err
		}
		candidate, class, err := classifyIdentityHandleRow(view, digest, string(iter.Key()[len(prefix):]))
		if err != nil {
			return HandleCandidates{}, err
		}
		switch class {
		case handleRowIncomplete:
			result.Incomplete = true
			incomplete++
		case handleRowPrivate:
			private++
			if private == 1025 {
				result.Incomplete = true
			}
		case handleRowPublicHidden:
			publicHidden++
			result.Truncated = publicHidden == 257
		case handleRowVisible:
			result.Overflow = len(result.Rows) >= maxRows
			if !result.Overflow {
				result.Rows = append(result.Rows, candidate)
			}
		}
		if incomplete == 65 || private == 1025 || result.Truncated || result.Overflow {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return HandleCandidates{}, storage.WrapReadError(err)
	}
	return result, nil
}

type handleRowClass uint8

const (
	handleRowIncomplete handleRowClass = iota
	handleRowPrivate
	handleRowPublicHidden
	handleRowVisible
)

func classifyIdentityHandleRow(view identitySnapshot, digest, row string) (HandleCandidate, handleRowClass, error) {
	order, suffix, ok := strings.Cut(row, ":")
	op, valid := decodeItemKeyOutpoint([]byte(suffix), "")
	if !ok || !isIdentityOrder(order) || !valid || identityEvidenceSuffix(op.Txid, op.Index) != suffix {
		return HandleCandidate{}, handleRowIncomplete, nil
	}
	get := func(key string) ([]byte, error) { return readIdentityValue(view, key) }
	if _, withheld, err := readIdentityWithheld(get, suffix); err != nil || withheld {
		return HandleCandidate{}, handleRowPrivate, err
	}
	if protected, err := storage.ReadOutputProtected(view, topics.IdentityTopicName, op); err != nil || protected {
		return HandleCandidate{}, handleRowPrivate, storage.WrapReadError(err)
	}

	state, err := storage.ReadOutputState(view, topics.IdentityTopicName, op)
	if errors.Is(err, storage.ErrUnreadableOutput) {
		return HandleCandidate{}, handleRowIncomplete, nil
	}
	if err != nil || state != storage.OutputLive {
		return HandleCandidate{}, handleRowPublicHidden, storage.WrapReadError(err)
	}
	if gone, err := get(identityTombstonePrefix + suffix); err != nil || gone != nil {
		return HandleCandidate{}, handleRowPublicHidden, err
	}
	id, _, err := readPairedIdentityRID(suffix, get)
	if err != nil || id == "" {
		return HandleCandidate{}, handleRowIncomplete, err
	}
	if revoked, err := get(identityGonePrefix + id); err != nil || revoked != nil {
		return HandleCandidate{}, handleRowPublicHidden, err
	}
	body, err := get(identityItemPrefix + suffix)
	if err != nil {
		return HandleCandidate{}, handleRowIncomplete, err
	}
	rec := decodeIdentityRecord(body, suffix).v2
	if !matchesIdentityHandleRow(rec, op, digest, row) {
		return HandleCandidate{}, handleRowIncomplete, nil
	}
	return HandleCandidate{Outpoint: *op, Subject: rec.IdentityKey, AdmittedAt: rec.AdmittedAt}, handleRowVisible, nil
}

func matchesIdentityHandleRow(rec *identityRecordV2, op *transaction.Outpoint, digest, row string) bool {
	if rec == nil || identityHandleDigest(*rec) != digest {
		return false
	}
	order, err := identityOrderKey(rec.AdmittedAt, op)
	return err == nil && string(order) == row
}
