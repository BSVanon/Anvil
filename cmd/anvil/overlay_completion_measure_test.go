package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

var s8Copy = flag.String("s8-copy", "", "standalone writable copy of the node data directory")
var s8Config = flag.String("s8-config", "", "optional TOML for the measured node's network and overlay settings")

func TestOverlayCompletionMeasureS8(t *testing.T) {
	dir := *s8Copy
	if dir == "" {
		t.Skip("pass -s8-copy with an offline copy of the node data directory")
	}
	lock, err := nodepost.LockDataDir(dir)
	require.NoError(t, err, "measurement requires an offline data directory")
	defer lock.Close()
	var body []byte
	if *s8Config != "" {
		var err error
		body, err = os.ReadFile(*s8Config)
		require.NoError(t, err)
	}
	cfg, err := config.Parse(body)
	require.NoError(t, err)
	dbPath := filepath.Join(dir, "overlay")
	db, err := leveldb.OpenFile(dbPath, &opt.Options{ErrorIfMissing: true})
	require.NoError(t, err)
	defer db.Close()
	head, err := headers.NewStoreForNetwork(filepath.Join(dir, "headers"), cfg.BSV.ChainNetwork())
	require.NoError(t, err)
	defer head.Close()
	store := storage.NewForBoot(db)
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, LookupDB: db, HeadersStore: head, LookupIndexMarkerDir: dbPath,
		DeclaredDir: filepath.Join(dir, "topics"), BuiltinTopics: cfg.Overlay.BuiltinTopics,
		TopicMaxBytes: cfg.Overlay.TopicMaxBytes, TopicQuotaWarnPercent: cfg.Overlay.TopicQuotaWarnPercent,
	})
	require.NoError(t, err)
	stats := v3engine.BootCompletionStats(eng)
	legacyWithoutBEEF, err := store.LegacyWithoutBEEFCount()
	require.NoError(t, err)
	active, _, err := store.ActiveAbandonmentCounts()
	require.NoError(t, err)
	t.Logf("scan=%s completion=%s pairs_scanned=%d unapplied=%d completed=%d legacy_without_beef=%d active_abandonments=%d",
		stats.Scan, stats.Completion, stats.Scanned, stats.Unapplied, stats.Completed, legacyWithoutBEEF, active)
}

func TestOverlayCompletionMeasureS8RejectsLiveDataDir(t *testing.T) {
	dir := t.TempDir()
	lock, err := nodepost.LockDataDir(dir)
	require.NoError(t, err)
	defer lock.Close()
	exe, err := os.Executable()
	require.NoError(t, err)
	body, err := exec.CommandContext(t.Context(), exe, "-test.run=^TestOverlayCompletionMeasureS8$", "-s8-copy", dir).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(body), nodepost.ErrDaemonRunning.Error())
}
