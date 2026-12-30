package lookups

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestMessageBoxSalvageBackfillsRecipientIndex(t *testing.T) {
	testMessageBoxSalvage(t, false)
}

func TestMessageBoxSalvageCutBeforeMarkerDelete(t *testing.T) {
	testMessageBoxSalvage(t, true)
}

func testMessageBoxSalvage(t *testing.T, cut bool) {
	t.Helper()
	dir := t.TempDir()
	d, err := overlay.NewDirectory(dir)
	require.NoError(t, err)
	s := NewMessageBoxLookupService(d.DB())
	identity := mbIdentity(t)
	recipient := hex.EncodeToString(identity)
	host := "https://fixture.example.test"
	tx := mbBuildTx(t, identity, host)
	mbStoreLegacyRecord(t, s, recipient, host, 1, mbPayload(t, s, tx, 0))
	require.Len(t, mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: recipient}).Formulas, 1)
	require.NoError(t, d.DB().Delete(mbIndexKey(recipient, 1, tx.TxID(), 0), nil))
	require.NoError(t, d.DB().CompactRange(util.Range{}))
	require.NoError(t, d.Close())
	manifests, err := filepath.Glob(filepath.Join(dir, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, manifest := range manifests {
		require.NoError(t, os.WriteFile(manifest, []byte("corrupt manifest"), 0o600))
	}
	if cut {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "salvage-pending"), nil, 0600))
		recovered, err := leveldb.RecoverFile(dir, nil)
		require.NoError(t, err)
		require.NoError(t, recovered.Close())
	}

	d, err = overlay.NewDirectory(dir)
	require.NoError(t, err)
	defer d.Close()
	s = NewMessageBoxLookupService(d.DB())
	require.Len(t, mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: recipient}).Formulas, 1)
}
