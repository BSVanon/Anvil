package lookup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDeclaredRepeatKeepsAdmissionTime(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	first := time.Unix(100, 0)
	now := first
	s := fixtureService(t, db, fixtureDeclaration(), Options{Now: func() time.Time { return now }})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	admitFixture(t, s, tx, 0)
	snapshot := s.generation.Load()
	now = now.Add(time.Hour)
	admitFixture(t, s, tx, 0)
	body, err := db.Get(s.primaryKey(*tx.TxID(), 0), nil)
	require.NoError(t, err)
	record, ok := decodeRecord(body)
	require.True(t, ok)
	require.NotNil(t, record.AdmittedAt)
	require.Equal(t, first.Unix(), *record.AdmittedAt)
	require.Equal(t, snapshot, s.generation.Load())
}
