package lookup

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestDamagedRemovalRebuildsUsageAndRetiresOnlyItsOutput(t *testing.T) {
	db, _ := fixtureDB(t)
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "damaged-usage"})
	damaged := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	healthy := fixtureTx(t, `{"tag":"B","group":"x","rank":2}`)
	admitUsageFixture(t, service, healthy)
	want := service.StoredBytes()
	admitUsageFixture(t, service, damaged)
	require.Greater(t, service.StoredBytes(), want)

	point := usageOutpoint(damaged)
	primary := service.primaryKey(point.Txid, point.Index)
	require.NoError(t, db.Put(primary, []byte("{"), nil))
	require.NoError(t, db.Put(service.usageKey, []byte("invalid"), nil))

	err := service.OutputNoLongerRetainedInHistory(t.Context(), point, service.DeclaredManager())
	require.Error(t, err)
	exists, err := db.Has(primary, nil)
	require.NoError(t, err)
	require.False(t, exists)
	require.Equal(t, want, service.StoredBytes())
	assertUsageState(t, db, service)
	iter := db.NewIterator(util.BytesPrefix(service.index), nil)
	defer iter.Release()
	for iter.Next() {
		require.NotEqual(t, primary, iter.Value())
	}
	require.NoError(t, iter.Error())
}
