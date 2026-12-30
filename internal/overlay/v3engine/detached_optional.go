package v3engine

import (
	"context"
	"errors"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Anvil's store has methods beyond engine.Storage that callers reach through
// the engine's storage by type assertion: the member sync cursor (named-peer
// pulls), the member listing (the member sync route) and the public-output
// marker (advertisement reconcile). The engine holds detachedStorage, not the
// store, so each of them must be passed through here or the assertion fails
// silently. The interfaces below pin the shapes, and the compile-time
// assertions fail the build if the wrapper loses one.

// errOptionalStorage is returned when the wrapped store lacks a method.
var errOptionalStorage = errors.New("storage method unavailable")

type memberCursorStore interface {
	GetMemberSyncCursor(context.Context, string, string) (float64, *transaction.Outpoint, error)
	UpdateMemberSyncCursor(context.Context, string, string, float64, *transaction.Outpoint) error
}

type publicOutputStore interface {
	MakeOutputsPublic(context.Context, string, []*transaction.Outpoint) error
}

var (
	_ memberCursorStore = detachedStorage{}
	_ memberSyncStorage = detachedStorage{}
	_ memberScanStorage = detachedStorage{}
	_ publicOutputStore = detachedStorage{}
	_ gaspNodeSizer     = detachedStorage{}
)

// GetMemberSyncCursor passes the read through (see reading).
func (s detachedStorage) GetMemberSyncCursor(ctx context.Context, host, topic string) (float64, *transaction.Outpoint, error) {
	inner, ok := s.inner.(memberCursorStore)
	if !ok {
		return 0, nil, errOptionalStorage
	}
	return inner.GetMemberSyncCursor(reading(ctx), host, topic)
}

// UpdateMemberSyncCursor writes without cancellation, as every write here.
func (s detachedStorage) UpdateMemberSyncCursor(ctx context.Context, host, topic string, score float64, after *transaction.Outpoint) error {
	inner, ok := s.inner.(memberCursorStore)
	if !ok {
		return errOptionalStorage
	}
	return inner.UpdateMemberSyncCursor(context.WithoutCancel(ctx), host, topic, score, after)
}

// FindMemberUTXOsForTopic passes the read through (see reading).
func (s detachedStorage) FindMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	inner, ok := s.inner.(memberSyncStorage)
	if !ok {
		return nil, errOptionalStorage
	}
	return inner.FindMemberUTXOsForTopic(reading(ctx), topic, since, after, limit, includeBEEF)
}

// ScanMemberUTXOsForTopic passes the bounded read through (see reading).
func (s detachedStorage) ScanMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBEEF bool) ([]*engine.Output, *anvilstorage.MemberScanResume, error) {
	inner, ok := s.inner.(memberScanStorage)
	if !ok {
		return nil, nil, errOptionalStorage
	}
	return inner.ScanMemberUTXOsForTopic(reading(ctx), topic, since, after, limit, includeBEEF)
}

// MakeOutputsPublic writes without cancellation.
func (s detachedStorage) MakeOutputsPublic(ctx context.Context, topic string, outpoints []*transaction.Outpoint) error {
	inner, ok := s.inner.(publicOutputStore)
	if !ok {
		return errOptionalStorage
	}
	return inner.MakeOutputsPublic(context.WithoutCancel(ctx), topic, outpoints)
}

// HasOwed exposes completion debt to the legacy acknowledgement boundary.
func (s detachedStorage) HasOwed(topic string, txid *chainhash.Hash) (bool, error) {
	store, ok := s.inner.(interface {
		HasOwed(string, *chainhash.Hash) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return store.HasOwed(topic, txid)
}
