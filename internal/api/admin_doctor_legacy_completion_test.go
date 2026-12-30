package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestAdminDoctorLegacyCompletionBoot(t *testing.T) {
	const summary = "overlay first-boot sweep kept legacy records without transaction data"
	for _, tc := range []struct {
		name, warning string
		swept         bool
	}{
		{name: "legacy_missing", swept: true},
		{name: "live_missing", warning: "missing_admission_beef"},
		{name: "legacy_unreadable", swept: true, warning: "unreadable_admission_beef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "overlay")
			head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })
			db, err := leveldb.OpenFile(path, nil)
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: completionTestTopic, Txid: chainhash.Hash{1}}
			store := storage.New(db)
			vouts := []uint32{0}
			if tc.warning == "" {
				vouts = append(vouts, 1) // A swept pair is counted once even with multiple outputs.
			}
			require.NoError(t, store.InsertOutputs(t.Context(), pair.Topic, &pair.Txid, vouts, nil, nil, nil))
			require.False(t, store.BeginCompletionClaim(pair.Topic)())
			if tc.swept {
				require.NoError(t, db.Delete(fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, pair.Txid), nil))
				require.NoError(t, db.Delete(fmt.Appendf(nil, "owe:%s:%s", pair.Topic, pair.Txid), nil))
			}
			if tc.name == "legacy_unreadable" {
				require.NoError(t, db.Put(fmt.Appendf(nil, "beef3:%s", pair.Txid), []byte{0xff}, nil))
			}
			require.NoError(t, db.Close())

			for boot := range 2 {
				t.Run(fmt.Sprintf("boot_%d", boot+1), func(t *testing.T) {
					db, err := leveldb.OpenFile(path, nil)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					store := storage.NewForBoot(db)
					var logs bytes.Buffer
					eng, err := v3engine.New(&v3engine.Config{
						Storage: store, LookupDB: db, HeadersStore: head, BuiltinTopics: []string{},
						Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
					})
					require.NoError(t, err)
					require.True(t, store.BeginCompletionClaim(pair.Topic)())
					owed, err := store.ReadOwed(pair)
					require.NoError(t, err)
					require.Nil(t, owed)
					active, topics, err := store.ActiveAbandonmentCounts(pair.Topic)
					require.NoError(t, err)
					entries, err := store.Abandonments()
					require.NoError(t, err)
					srv := completionDoctorServer(store)
					t.Cleanup(srv.Close)
					row := doctorResultByID(t, completionDoctorRows(t, srv), doctor.IndexCompletionAbandonedID)
					var expectedLog map[string]any
					if tc.warning == "" {
						require.Zero(t, active)
						require.Zero(t, topics[pair.Topic])
						require.Empty(t, entries)
						require.Equal(t, doctor.StatusOK, row.Status)
						require.Equal(t, float64(0), row.Fields["count"])
						require.Equal(t, float64(1), row.Fields["legacy_without_beef"])
						before := logs.Len()
						require.NoError(t, v3engine.RepairOverlayCompletion(t.Context(), eng))
						require.Equal(t, before, logs.Len())
						expectedLog = map[string]any{"level": "INFO", "msg": summary, "count": float64(1)}
					} else {
						require.Equal(t, 1, active)
						require.Equal(t, 1, topics[pair.Topic])
						require.Len(t, entries, 1)
						require.Equal(t, tc.warning, entries[0].ErrorClass)
						require.Equal(t, doctor.StatusWarn, row.Status)
						require.Equal(t, float64(1), row.Fields["count"])
						expectedLog = map[string]any{"level": "WARN", "msg": "overlay completion abandoned", "error_class": tc.warning}
					}
					var matched []map[string]any
					for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
						if len(line) == 0 {
							continue
						}
						var record map[string]any
						require.NoError(t, json.Unmarshal(line, &record))
						if record["level"] == "WARN" || record["msg"] == summary {
							delete(record, "time")
							matched = append(matched, record)
						}
					}
					if boot == 0 {
						require.Equal(t, []map[string]any{expectedLog}, matched)
					} else {
						require.Empty(t, matched)
					}
					if tc.warning != "" {
						require.Equal(t, float64(0), row.Fields["legacy_without_beef"])
					}
				})
			}
		})
	}
}
