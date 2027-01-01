package api

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

type readOnlyOnAdmission struct {
	engine.LookupService
	db            *leveldb.DB
	afterReadOnly func()
}

func (r readOnlyOnAdmission) OutputAdmittedByTopic(ctx context.Context, output *engine.OutputAdmittedByTopic) error {
	if err := r.db.SetReadOnly(); err != nil {
		return err
	}
	if r.afterReadOnly != nil {
		r.afterReadOnly()
	}
	return r.LookupService.OutputAdmittedByTopic(ctx, output)
}

func TestCompleteLookupReadOnlySharedIndexAcrossRestart(t *testing.T) {
	t.Cleanup(health.Default.Reset)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "overlay")
	head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = head.Close() })
	overlaytest.SeedFundingBlock(t, head)
	tagged, op := completeStoredUMP(t)
	selector := fmt.Sprintf(`{"presentationHash":%q}`, completePresentation)
	for _, phase := range []string{"failed admission", "restart"} {
		t.Run(phase, func(t *testing.T) {
			db, err := leveldb.OpenFile(dbPath, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			store := storage.New(db)
			eng, err := v3engine.New(&v3engine.Config{
				Storage: store, LookupDB: db, HeadersStore: head, LookupIndexMarkerDir: dbPath,
				IdentityLookup: bootTestIdentityLookup(t, store, db),
			})
			require.NoError(t, err)
			if phase == "failed admission" {
				name := topics.UMPLookupServiceName
				service, ok := eng.GetLookupService(name)
				require.True(t, ok)
				eng.RegisterLookupService(name, readOnlyOnAdmission{LookupService: service, db: db})
				_, _ = eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
				eng.RegisterLookupService(name, service)
			}
			topic, spent := topics.UMPTopicName, false
			out, err := store.FindOutput(t.Context(), op, &topic, &spent, true)
			require.NoError(t, err)
			require.NotNil(t, out.Beef)
			wantTotal := "0"
			if phase == "restart" {
				wantTotal = "1"
			}
			checkCompleteStoredRoutes(t, eng, []string{selector}, wantTotal, "false")
			owed, err := store.HasOwed(topic, &op.Txid)
			require.NoError(t, err)
			require.Equal(t, phase == "failed admission", owed)
			require.NoFileExists(t, filepath.Join(dbPath, "lk_incomplete3:"+topic))
		})
	}
}
