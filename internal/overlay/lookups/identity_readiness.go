package lookups

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/passlife"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

var errIdentityCompletionPending = errors.New("identity index completion pending")

func (s *IdentityLookupService) MarkDirty() error {
	s.conversion.life.MarkDirty()
	return nil
}

// State is the current identity index state for local consumers.
func (s *IdentityLookupService) State() string {
	return s.identityIndexState(s.conversion.life.Snapshot())
}

func (s *IdentityLookupService) identityIndexState(state passlife.Snapshot) string {
	switch {
	case !s.IdentityEvidenceReady():
		return health.IdentityIndexClosed
	case !state.RetryAt.IsZero():
		return health.IdentityIndexRetrying
	case state.Running:
		if s.conversion.converted.Load() {
			return health.IdentityIndexVerifying
		}
		return health.IdentityIndexConverting
	case !s.conversion.converted.Load():
		if pass := s.conversion.outcome.Load(); pass != nil && pass.running {
			return health.IdentityIndexConverting
		}
		return health.IdentityIndexUnconverted
	case state.Verified && s.writer.store.BeginCompletionClaim(topics.IdentityTopicName)():
		return health.IdentityIndexReady
	default:
		return health.IdentityIndexDirty
	}
}

func (s *IdentityLookupService) IdentityIndexReady() bool {
	return s.State() == health.IdentityIndexReady
}

// BeginIdentityReadinessClaim brackets the answer across a dirty epoch change.
func (s *IdentityLookupService) BeginIdentityReadinessClaim() func() bool {
	state := s.conversion.life.Snapshot()
	ready := s.identityIndexState(state) == health.IdentityIndexReady
	return func() bool {
		return ready && s.IdentityIndexReady() && s.conversion.life.Snapshot().Epoch == state.Epoch
	}
}

// FinalizeIdentityIndexBoot runs after the engine settles its boot callbacks.
func (s *IdentityLookupService) FinalizeIdentityIndexBoot(markerDir string, markerCleared func()) {
	s.conversion.markerDir = markerDir
	s.conversion.markerCleared = markerCleared
	if pass := s.conversion.outcome.Load(); pass != nil && pass.complete {
		// The boot passes precede the engine, including any boot dirty mark.
		_ = s.publishIdentityEpoch(context.Background(), 0)
	}
}

type IdentityVerifyOptions struct {
	Backoff         passlife.Backoff
	ReadTransaction func(*chainhash.Hash) (*transaction.Transaction, error)
}

// VerifyIdentityIndex runs the worker until ctx ends. The caller owns its lifetime.
func (s *IdentityLookupService) VerifyIdentityIndex(ctx context.Context, options IdentityVerifyOptions) {
	if !s.IdentityEvidenceReady() {
		return
	}
	s.conversion.readTransaction = options.ReadTransaction
	s.conversion.life.Run(ctx, options.Backoff, true, func(ctx context.Context, epoch uint64) error {
		if err := s.runIdentityPass(ctx, topics.CheckIdentityOutput, epoch, true); err != nil {
			return err
		}
		return s.publishIdentityEpoch(ctx, epoch)
	})
}

func (s *IdentityLookupService) publishIdentityEpoch(ctx context.Context, epoch uint64) error {
	return s.conversion.life.Publish(ctx, epoch, func() error {
		err := s.publishIdentityReadiness(ctx)
		if err != nil && !errors.Is(err, errIdentityCompletionPending) {
			pass := *s.conversion.outcome.Load()
			pass.transient++
			pass.complete = false
			s.conversion.outcome.Store(&pass)
		}
		return err
	})
}

func (s *IdentityLookupService) publishIdentityReadiness(ctx context.Context) error {
	if s.checkIdentityConversion() != nil || !s.writer.store.BeginCompletionClaim(topics.IdentityTopicName)() {
		return errIdentityCompletionPending
	}
	if err := s.writer.clearLegacyIdentityIncomplete(ctx, s.conversion.markerDir); err != nil {
		return err
	}
	if s.conversion.markerCleared != nil {
		s.conversion.markerCleared()
	}
	return nil
}

func (w *identityWriter) clearLegacyIdentityIncomplete(ctx context.Context, dir string) error {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Earlier engines wrote this storage marker or its file fallback.
	key := "lk_incomplete3:" + topics.IdentityTopicName
	present, err := w.db.Has([]byte(key), nil)
	if err != nil {
		return err
	}
	if present {
		batch := new(leveldb.Batch)
		batch.Delete([]byte(key))
		if err := w.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
			return err
		}
	}
	if dir != "" {
		err := os.Remove(filepath.Join(dir, key))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
