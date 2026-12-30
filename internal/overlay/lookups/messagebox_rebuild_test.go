package lookups

import (
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func TestMessageBox_RebuildOnce(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		name := "second_instance"
		if reopen {
			name = "second_boot"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "ldb")
			open := func() *leveldb.DB {
				db, err := leveldb.OpenFile(dir, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			db := open()
			// The same obsolete key witnesses a scan on the first and second starts.
			key := []byte(mbIDPrefix + "obsolete")
			require.NoError(t, db.Put(key, nil, nil))
			NewMessageBoxLookupService(db)
			_, err := db.Get(key, nil)
			require.ErrorIs(t, err, leveldb.ErrNotFound)

			require.NoError(t, db.Put(key, nil, nil))
			if reopen {
				require.NoError(t, db.Close())
				db = open()
			}
			NewMessageBoxLookupService(db)
			_, err = db.Get(key, nil)
			require.NoError(t, err, "the completed layout must skip the repair scan")
		})
	}
}

// The fixture keeps its journal within one block, so each repair write
// reaches the backing writer once. A cut rejects the write before it lands.
type mbRepairJournal struct {
	storage.Storage
	writes int
	cutAt  int
}

func (s *mbRepairJournal) Create(fd storage.FileDesc) (storage.Writer, error) {
	writer, err := s.Storage.Create(fd)
	if err != nil || fd.Type != storage.TypeJournal {
		return writer, err
	}
	return &mbRepairJournalWriter{Writer: writer, journal: s}, nil
}

type mbRepairJournalWriter struct {
	storage.Writer
	journal *mbRepairJournal
}

func (w *mbRepairJournalWriter) Write(p []byte) (int, error) {
	w.journal.writes++
	if w.journal.writes == w.journal.cutAt {
		return 0, io.ErrUnexpectedEOF
	}
	return w.Writer.Write(p)
}

func TestMessageBox_RebuildBatches(t *testing.T) {
	for _, cut := range []bool{false, true} {
		name := "large_index"
		if cut {
			name = "cut_and_reopen"
		}
		t.Run(name, func(t *testing.T) {
			journal := &mbRepairJournal{Storage: storage.NewMemStorage()}
			t.Cleanup(func() { _ = journal.Storage.Close() })
			open := func() *leveldb.DB {
				db, err := leveldb.Open(journal, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			db := open()
			s := &MessageBoxLookupService{db: db}
			identity := mbIdentity(t)
			recipient := hex.EncodeToString(identity)
			tx := mbBuildTx(t, identity, "https://repair.example")
			mbStoreLegacyRecord(t, s, recipient, "https://repair.example", 1, mbPayload(t, s, tx, 0))
			require.NoError(t, db.Delete(mbIndexKey(recipient, 1, tx.TxID(), 0), nil))

			batch := new(leveldb.Batch)
			stale := func(i int) []byte { return []byte(fmt.Sprintf("%s%03d", mbIDPrefix, i)) }
			const count = 300
			for i := range count {
				batch.Put(stale(i), nil)
			}
			require.NoError(t, db.Write(batch, nil))
			journal.writes = 0
			if cut {
				journal.cutAt = 2
			}
			s = NewMessageBoxLookupService(db)
			require.Greater(t, journal.writes, 1, "repair must write more than one batch")
			if cut {
				_, err := db.Get(stale(0), nil)
				require.ErrorIs(t, err, leveldb.ErrNotFound, "the first batch landed")
				_, err = db.Get(stale(count-1), nil)
				require.NoError(t, err, "the first batch left repair work for the next boot")
				require.NoError(t, db.Close())
				journal.cutAt = 0
				db = open()
				// The first query on the reopened DB can also resume the pass.
				s = &MessageBoxLookupService{db: db}
			}
			answer := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: recipient})
			require.Len(t, answer.Formulas, 1)
			require.Equal(t, *tx.TxID(), answer.Formulas[0].Outpoint.Txid)
			_, err := db.Get(stale(count-1), nil)
			require.ErrorIs(t, err, leveldb.ErrNotFound)
		})
	}
}
