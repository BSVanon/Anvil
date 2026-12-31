package lookups

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type identityEvidenceReadFault struct {
	*leveldb.DB
	key string
	err error
}

func (db identityEvidenceReadFault) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if string(key) == db.key {
		return nil, db.err
	}
	return db.DB.Get(key, opts)
}

func TestIdentityEvidenceBootLatch(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		s := newIdentityLookup(t)
		require.False(t, s.IdentityEvidenceReady())
		require.Equal(t, health.IdentityEvidenceClosed, s.IdentityEvidenceStatus().State)
		require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
		require.True(t, s.IdentityEvidenceReady())
		require.Equal(t, health.IdentityEvidenceComplete, s.IdentityEvidenceStatus().State)
	})
	t.Run("persistent read failure", func(t *testing.T) {
		s := newIdentityLookup(t)
		tx, _ := writerCertificate(t, identityHandleType, 70)
		point := seedPassLegacy(t, s, tx, false)
		failure := errors.New("read failed at /private/storage")
		s.writer.store = storage.NewForBoot(identityEvidenceReadFault{s.db, "beef3:" + point.Txid.String(), failure})
		require.ErrorIs(t, s.RunIdentityEvidencePass(t.Context()), storage.ErrRead)
		require.False(t, s.IdentityEvidenceReady())
		status := s.IdentityEvidenceStatus()
		require.Equal(t, health.IdentityEvidenceFailed, status.State)
		require.Zero(t, status.Unresolved)
	})
	t.Run("durable counts", func(t *testing.T) {
		s := newIdentityLookup(t)
		tx, _ := writerCertificate(t, identityHandleType, 71)
		point := seedPassLegacy(t, s, tx, true)
		putIdentityEventRow(t, s.db, "beef3:"+point.Txid.String(), []byte("unreadable"))
		putIdentityEventRow(t, s.db, identityUnresolvedPrefix+keySuffix(point), []byte(`{"boots":7}`))
		putIdentityEventRow(t, s.db, identityPendingPrefix+keySuffix(point), nil)
		require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
		require.True(t, s.IdentityEvidenceReady())
		status := s.IdentityEvidenceStatus()
		require.True(t, status.CountsReadable)
		require.Equal(t, 1, status.Unresolved)
		require.Equal(t, 1, status.PermanentlyUnresolved)
		require.Equal(t, 1, status.Pending)
		require.NoError(t, s.db.Delete([]byte(identityPendingPrefix+keySuffix(point)), nil))
		require.Zero(t, s.IdentityEvidenceStatus().Pending)
	})
}
