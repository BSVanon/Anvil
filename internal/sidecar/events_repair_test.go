package sidecar

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Recovery keeps the sequence: a damaged manifest must not restart the
// numbering below a side-car's cursor.
func TestDamagedManifestRecoversAndKeepsSequence(t *testing.T) {
	f := eventControl(t, "chain.tip")
	for i := uint32(1); i <= 3; i++ {
		f.journal.RecordTip(i, testHash("tip"))
	}
	waitForSeq(t, f.journal, 3)
	epoch := readEpoch(t, f.journal)
	f.Close()
	path := filepath.Join(f.dir, "sidecar-events")
	manifests, err := filepath.Glob(filepath.Join(path, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, manifest := range manifests {
		require.NoError(t, os.WriteFile(manifest, []byte("garbage"), 0600))
	}

	j := newJournal(f.dir, slog.Default())
	j.subscribe([]Entry{f.entry})
	t.Cleanup(j.close)
	waitForOpen(t, j)
	require.NotEqual(t, epoch, readEpoch(t, j), "repair rotates the epoch")
	query := eventQuery{after: 3, limit: 10}
	query.families[chainTip] = true
	page, _, expired, err := j.read(context.Background(), query)
	require.NoError(t, err)
	// Recovery keeps the high-water mark, so the cursor at 3 is caught up.
	require.Equal(t, uint64(3), page.Next)
	require.Empty(t, page.Events)
	require.False(t, expired)
	// And the sequence really continues: the next event is 4, not a number
	// repair advanced the high-water mark to.
	j.RecordTip(4, testHash("after"))
	waitForSeq(t, j, 4)
	page, _, _, err = j.read(context.Background(), eventQuery{after: 3, limit: 10, families: query.families})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, uint64(4), page.Events[0].Seq)
}
