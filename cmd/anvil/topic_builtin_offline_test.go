package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func allOfflineTopicRows(t *testing.T, db *leveldb.DB) map[string]string {
	t.Helper()
	it := db.NewIterator(nil, nil)
	defer it.Release()
	rows := make(map[string]string)
	for it.Next() {
		rows[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Error())
	return rows
}

func TestTopicOfflineRefusesBuiltinManagers(t *testing.T) {
	const refusal = "offline topic prune and reindex are unavailable for built-in topics"
	cfg := new(config.Config)
	cfg.Node.DataDir = t.TempDir()
	cfg.Overlay.BuiltinTopics = []string{}
	overlayDir := filepath.Join(cfg.Node.DataDir, "overlay")
	topicsDir := filepath.Join(cfg.Node.DataDir, "topics")

	var managers []string
	for _, name := range v3engine.ReservedTopicNames() {
		if strings.HasPrefix(name, "tm_") {
			managers = append(managers, name)
		}
	}
	require.Contains(t, managers, "tm_identity")
	for _, command := range []string{"prune", "reindex"} {
		for _, manager := range managers {
			t.Run("unopened/"+command+"/"+manager, func(t *testing.T) {
				// Use a fresh path for each attempt so a write cannot mask a
				// later command opening its database.
				fresh := *cfg
				fresh.Node.DataDir = t.TempDir()
				assert.EqualError(t, runTopicOffline(command, manager, &fresh, topicsDir), refusal)
				_, err := os.Stat(filepath.Join(fresh.Node.DataDir, "overlay"))
				require.ErrorIs(t, err, os.ErrNotExist)
			})
		}
	}

	directory, err := anviloverlay.NewDirectory(overlayDir)
	require.NoError(t, err)
	for _, manager := range managers {
		require.NoError(t, directory.DB().Put([]byte(v3engine.DeclaredNamespace(manager, "old")+"\x00p:x"), []byte{1}, nil))
		require.NoError(t, directory.DB().Put([]byte("cons3:"+manager+":fixture"), []byte{2}, nil))
	}
	require.NoError(t, directory.DB().Put([]byte("lk_identity:v2:rid:fixture"), []byte{3}, nil))
	before := allOfflineTopicRows(t, directory.DB())
	require.NoError(t, directory.Close())
	for _, command := range []string{"prune", "reindex"} {
		for _, manager := range managers {
			t.Run("seeded/"+command+"/"+manager, func(t *testing.T) {
				assert.EqualError(t, runTopicOffline(command, manager, cfg, topicsDir), refusal)
				opened, err := anviloverlay.NewDirectory(overlayDir)
				require.NoError(t, err)
				defer opened.Close()
				require.Equal(t, before, allOfflineTopicRows(t, opened.DB()))
			})
		}
	}
}
