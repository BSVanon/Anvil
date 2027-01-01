package lookups

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type identityGetter interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}

type identitySnapshot interface {
	identityGetter
	prefixIterator
	Has([]byte, *opt.ReadOptions) (bool, error)
	Release()
}

func readIdentityValue(view identityGetter, key string) ([]byte, error) {
	value, err := view.Get([]byte(key), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err == nil && value == nil {
		return []byte{}, nil
	}
	return storage.ReadResult(value, err)
}

type identityVisibility uint8

const (
	identityHidden identityVisibility = iota
	identityProtected
	identityVisible
)

// Keep an identity sentinel while sharing the existing refusal on every wire.
var errIdentityEvidenceUnavailable = fmt.Errorf("%w", sidecar.ErrLookupUnavailable)

func (s *IdentityLookupService) checkIdentityEvidence() error {
	if !s.IdentityEvidenceReady() {
		return errIdentityEvidenceUnavailable
	}
	return nil
}

// openIdentityOutputFilter uses P1 for listing and graph visibility, with
// empty-topic semantics while the same boot latch is closed.
func (s *IdentityLookupService) openIdentityOutputFilter(ctx context.Context) (storage.TopicOutputCheck, func(), error) {
	if !s.IdentityEvidenceReady() {
		return nil, func() {}, nil
	}
	view, err := s.snapshot()
	if err != nil {
		return nil, func() {}, storage.WrapReadError(err)
	}
	return func(op *transaction.Outpoint) (bool, error) {
		visibility, err := s.identityVisibility(ctx, view, op)
		if errors.Is(err, errIdentityEvidenceUnavailable) {
			return false, nil
		}
		return visibility == identityVisible, err
	}, view.Release, nil
}

// identityVisibility checks an outpoint in the request's snapshot without loading BEEF.
func (s *IdentityLookupService) identityVisibility(ctx context.Context, view identitySnapshot, op *transaction.Outpoint) (identityVisibility, error) {
	if err := s.checkIdentityEvidence(); err != nil {
		return identityHidden, err
	}
	if err := ctx.Err(); err != nil {
		return identityHidden, err
	}
	state, err := storage.ReadOutputState(view, topics.IdentityTopicName, op)
	if errors.Is(err, storage.ErrUnreadableOutput) {
		return identityHidden, nil
	}
	if err != nil || state != storage.OutputLive {
		return storage.ReadResult(identityHidden, err)
	}

	get := func(key string) ([]byte, error) { return readIdentityValue(view, key) }
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	id, _, err := readPairedIdentityRID(suffix, get)
	if err != nil || id == "" {
		return identityHidden, err
	}
	revoked, err := get(identityGonePrefix + id)
	if err != nil || revoked != nil {
		return identityHidden, err
	}
	_, withheld, err := readIdentityWithheld(get, suffix)
	if err != nil || withheld {
		return identityHidden, err
	}
	gone, err := get(identityTombstonePrefix + suffix)
	if err != nil || gone != nil {
		return identityHidden, err
	}
	if provenance.IsPublicRequest(ctx) {
		protected, err := storage.ReadOutputProtected(view, topics.IdentityTopicName, op)
		if err != nil {
			return storage.ReadResult(identityHidden, err)
		}
		if protected {
			return identityProtected, nil
		}
	}
	return identityVisible, nil
}
