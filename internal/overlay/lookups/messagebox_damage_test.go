package lookups

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestMessageBoxRecipientMarkerDamage(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	stale := []byte(mbIDPrefix + "obsolete")
	require.NoError(t, db.Put(stale, nil, nil))
	require.NoError(t, db.Put([]byte(mbRecipientIndexMarker), []byte{0xff}, nil))
	NewMessageBoxLookupService(db)

	_, err = db.Get(stale, nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
	marker, err := db.Get([]byte(mbRecipientIndexMarker), nil)
	require.NoError(t, err)
	require.Empty(t, marker)

	require.NoError(t, db.Put(stale, nil, nil))
	NewMessageBoxLookupService(db)
	_, err = db.Get(stale, nil)
	require.NoError(t, err)
}
