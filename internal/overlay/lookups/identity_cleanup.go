package lookups

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var (
	errIdentityDirtyWithoutRevocation = errors.New("identity dirty mark has no revocation")
	errIdentityDirtySiblingsRemain    = errors.New("identity dirty mark has live siblings")
)

type identityCleanup struct {
	start sync.Once
	done  chan struct{}

	idsCleaned, siblingsWithheld, transient, missingRevocation atomic.Int64

	// Test hooks installed before starting the worker.
	afterScan      func()
	atPageBoundary func()
}

func (w *identityWriter) signalIdentityCleanup() {
	select {
	case w.cleanupSignal <- struct{}{}:
	default:
	}
}

// StartIdentityCleanup starts one worker and returns its shutdown channel.
func (s *IdentityLookupService) StartIdentityCleanup(ctx context.Context) <-chan struct{} {
	s.cleanup.start.Do(func() {
		s.cleanup.done = make(chan struct{})
		go func() {
			defer close(s.cleanup.done)
			s.runIdentityCleanup(ctx)
		}()
	})
	return s.cleanup.done
}

func (s *IdentityLookupService) runIdentityCleanup(ctx context.Context) {
	// Retain the next key to process for an id that needs retry.
	cursors := make(map[string][]byte)
	for ctx.Err() == nil {
		retry := s.scanDirtyIdentities(ctx, cursors)
		if s.cleanup.afterScan != nil {
			s.cleanup.afterScan()
		}
		if retry && ctx.Err() == nil {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.writer.cleanupSignal:
		}
	}
}

func (s *IdentityLookupService) scanDirtyIdentities(ctx context.Context, cursors map[string][]byte) bool {
	var retry bool
	err := scanPrefix(s.db, []byte(identityDirtyPrefix), func(key, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, id, ok := parseIdentityMarkKey(string(key))
		if !ok {
			return nil
		}
		cursor, err := s.cleanDirtyIdentity(ctx, id, cursors[id])
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errIdentityDirtyWithoutRevocation):
			delete(cursors, id)
			s.cleanup.missingRevocation.Add(1)
		case err != nil:
			cursors[id] = cursor
			s.cleanup.transient.Add(1)
			retry = true
		default:
			delete(cursors, id)
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		s.cleanup.transient.Add(1)
		retry = true
	}
	return retry
}

func (s *IdentityLookupService) cleanDirtyIdentity(ctx context.Context, id string, cursor []byte) ([]byte, error) {
	w := s.writer
	if err := w.requireDirtyRevocation(id); err != nil {
		return cursor, err
	}
	prefix := identityRVOKey(id, "")
	if hook := s.cleanup.atPageBoundary; hook != nil {
		hook()
	}
	for {
		if err := ctx.Err(); err != nil {
			return cursor, err
		}
		page := util.BytesPrefix([]byte(prefix))
		if cursor != nil {
			page.Start = bytes.Clone(cursor)
		}
		iter := s.db.NewIterator(page, nil)
		examined := 0
		for examined < identitySpendSiblingLimit && iter.Next() {
			key := iter.Key()
			if err := s.cleanIdentitySibling(ctx, id, prefix, key); err != nil {
				iter.Release()
				return cursor, err
			}
			// LevelDB seeks inclusively. Resume strictly after this key.
			cursor = append(append(cursor[:0], key...), 0)
			examined++
		}
		err := storage.WrapReadError(iter.Error())
		iter.Release()
		if err != nil {
			return cursor, err
		}
		if examined > 0 && s.cleanup.atPageBoundary != nil {
			s.cleanup.atPageBoundary()
		}
		if examined < identitySpendSiblingLimit {
			break
		}
	}
	var next []byte
	err := w.applyCleanupChange(ctx, func(rev storage.TopicRevision) error {
		var removed bool
		var err error
		next, removed, err = w.clearDirtyIdentity(ctx, id, rev)
		if removed {
			s.cleanup.idsCleaned.Add(1)
		}
		return err
	})
	if next != nil {
		// An engine write can introduce a sibling behind the cursor. Resume
		// at the first remaining sibling without walking the clean prefix again.
		return next, err
	}
	return cursor, err
}

func (s *IdentityLookupService) cleanIdentitySibling(ctx context.Context, id, prefix string, key []byte) error {
	op, ok := decodeItemKeyOutpoint(key, prefix)
	if !ok || string(key) != prefix+identityEvidenceSuffix(op.Txid, op.Index) {
		return ctx.Err()
	}
	w := s.writer
	return w.applyCleanupChange(ctx, func(rev storage.TopicRevision) error {
		lookupIndexMu.Lock()
		defer lookupIndexMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := w.get(string(key))
		if err != nil || row == nil {
			return err
		}
		batch := new(leveldb.Batch)
		needed, err := w.appendRevokedSibling(batch, op, id, identityEvidenceSuffix(op.Txid, op.Index), true, true)
		if err != nil || !needed {
			return err
		}
		if err := w.commit(rev, batch); err != nil {
			return err
		}
		s.cleanup.siblingsWithheld.Add(1)
		return nil
	})
}

func (w *identityWriter) applyCleanupChange(ctx context.Context, change func(storage.TopicRevision) error) error {
	var err error
	// One attempt plus at most three recaptures after a stale revision.
	for range 4 {
		if err := ctx.Err(); err != nil {
			return err
		}
		rev, captureErr := w.captureRevision()
		if captureErr != nil {
			return captureErr
		}
		changeErr := change(rev)
		if !errors.As(changeErr, new(*identityRevisionConflict)) {
			return changeErr
		}
		err = changeErr
	}
	return err
}

func (w *identityWriter) requireDirtyRevocation(id string) error {
	body, err := w.get(identityGonePrefix + id)
	if err == nil && body == nil {
		return errIdentityDirtyWithoutRevocation
	}
	return err
}
