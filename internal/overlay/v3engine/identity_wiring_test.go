package v3engine

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestEngineIdentityRequiresSharedHandle(t *testing.T) {
	var cfg *Config
	eng, db := newTestEngineWith(t, func(config *Config) { cfg = config })
	_, found := eng.GetLookupService(topics.IdentityLookupServiceName)
	require.True(t, found)

	other, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	defer other.Close()
	bad := *cfg
	bad.LookupDB = other
	got, err := New(&bad)
	require.EqualError(t, err, "identity writer requires the storage database handle")
	require.Nil(t, got)
	prebuilt, err := lookups.NewIdentityLookupService(cfg.Storage, db)
	require.NoError(t, err)
	bad.IdentityLookup = prebuilt
	got, err = New(&bad)
	require.EqualError(t, err, "identity writer requires the storage database handle")
	require.Nil(t, got)

	bad.BuiltinTopics = []string{}
	_, err = New(&bad)
	require.NoError(t, err)

	cfg.LookupDB = db
	cfg.IdentityLookup = prebuilt
	bootTestIdentityLookup(t, cfg)
	_, err = New(cfg)
	require.NoError(t, err)
}
