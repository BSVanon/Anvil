package v3engine

import (
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestIdentityEventWriterFailureMarksDirty(t *testing.T) {
	raw, err := os.ReadFile("../topics/testdata/identity/published.hex")
	require.NoError(t, err)
	fixture, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, fixture.Outputs[0])
	_, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind)
	topic := topics.IdentityTopicName
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	txid := tx.TxID()
	atomic, err := beef.AtomicBytes(txid)
	require.NoError(t, err)

	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	writable := storage.New(db)
	require.NoError(t, writable.InsertOutputs(t.Context(), topic, txid, []uint32{0}, nil, beef, nil))
	// Settle the owed record so the failure takes the lookup's dirty hook.
	require.NoError(t, writable.SettleOwed(t.Context(), &overlay.AppliedTransaction{Topic: topic, Txid: txid}, false))
	// The legacy row must be upgraded, so the admission reaches a writer batch.
	item := []byte("lk_identity:item:" + txid.String() + ":0")
	legacy := []byte(`{"identity_key":"legacy","admitted_at":1}`)
	require.NoError(t, db.Put(item, legacy, nil))
	require.NoError(t, db.Close())

	readOnly, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = readOnly.Close() })
	store := storage.New(readOnly)
	service, err := lookups.NewIdentityLookupService(store, readOnly)
	require.NoError(t, err)
	reg, fallback := health.New(), t.TempDir()
	index := newBuiltinIndexState(store, fallback, reg)
	wrapped := countingLookup{inner: service, index: index, reg: reg, builtinTopic: topic}
	event := &engine.OutputAdmittedByTopic{Topic: topic, AtomicBEEF: atomic}
	require.False(t, index.incomplete(topic))
	require.ErrorIs(t, service.OutputAdmittedByTopic(t.Context(), event), leveldb.ErrReadOnly)
	require.ErrorIs(t, wrapped.OutputAdmittedByTopic(t.Context(), event), leveldb.ErrReadOnly)
	require.False(t, index.incomplete(topic))
	dirty, err := store.LookupIndexIncomplete(topic, fallback)
	require.NoError(t, err)
	require.False(t, dirty)
	require.Empty(t, reg.Snapshot().DeclaredReindexSuggested)
	after, err := readOnly.Get(item, nil)
	require.NoError(t, err)
	require.Equal(t, legacy, after)
}
