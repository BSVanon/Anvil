package v3engine

import (
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/syndtr/goleveldb/leveldb"
)

// newTestEngineWithSplitLookup lets tests fault lookup without faulting storage.
func newTestEngineWithSplitLookup(t *testing.T) (*engine.Engine, *leveldb.DB) {
	t.Helper()
	return newTestEngineWith(t, func(cfg *Config) {
		db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "lookup-ldb"), nil)
		if err != nil {
			t.Fatalf("open lookup db: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		cfg.LookupDB = db
		cfg.BuiltinTopics = []string{topics.UHRPTopicName, topics.UMPTopicName, topics.KVStoreTopicName, topics.MessageBoxTopicName}
	})
}
