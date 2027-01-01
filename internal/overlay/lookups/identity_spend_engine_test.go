package lookups

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type identitySpendEngineStore struct {
	*storage.Storage
	afterInsert func(context.Context, *chainhash.Hash) error
	afterMark   func()
}

func (s identitySpendEngineStore) InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, indexes []uint32, consumed []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash) error {
	if err := s.Storage.InsertOutputs(ctx, topic, txid, indexes, consumed, beef, ancillary); err != nil {
		return err
	}
	if s.afterInsert != nil {
		return s.afterInsert(ctx, txid)
	}
	return nil
}

func (s identitySpendEngineStore) MarkUTXOsAsSpent(ctx context.Context, points []*transaction.Outpoint, topic string, txid *chainhash.Hash) error {
	if err := s.Storage.MarkUTXOsAsSpent(ctx, points, topic, txid); err != nil {
		return err
	}
	if s.afterMark != nil {
		s.afterMark()
	}
	return nil
}

func identitySpendEngine(t *testing.T, s *IdentityLookupService, store engine.Storage, op *transaction.Outpoint) (*engine.Engine, overlay.TaggedBEEF) {
	t.Helper()
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hs.Close()) })
	overlaytest.SeedFundingBlock(t, hs)
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &op.Txid, SourceTxOutIndex: op.Index,
		SequenceNumber: transaction.DefaultSequenceNumber, UnlockingScript: &script.Script{}})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}})
	height := overlaytest.FundingHeight + 1
	prev, err := hs.HashAtHeight(height - 1)
	require.NoError(t, err)
	root := p2phash.Hash(*tx.TxID())
	require.NoError(t, hs.AddHeaders(height, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, &root, 0x1d00ffff, 0)}))
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Hash: tx.TxID(), Txid: new(true)}}})
	body, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	proof, _, err := transaction.NewBeefFromAtomicBytes(body)
	require.NoError(t, err)
	require.Nil(t, proof.FindTransactionByHash(&op.Txid), "the spending notification has no source transaction")
	eng := engine.NewEngine(&engine.Config{
		Storage: store, ChainTracker: hs,
		Managers: map[string]engine.TopicManager{
			writerIdentityTopic: topics.NewAdapter(writerIdentityTopic, topics.NewIdentityTopicManager(), &overlay.MetaData{}),
		},
		LookupServices: map[string]engine.LookupService{topics.IdentityLookupServiceName: s},
	})
	return eng, overlay.TaggedBEEF{Beef: body, Topics: []string{writerIdentityTopic}}
}

func TestIdentitySpendHistoricalReplay(t *testing.T) {
	ExerciseIdentityGASPReplay(t, func(*engine.Engine, *transaction.Outpoint) {})
}

// ExerciseIdentityGASPReplay lets the HTTP fixtures observe the spent and
// withheld primary on the same engine as the held historical replay.
func ExerciseIdentityGASPReplay(t *testing.T, check func(*engine.Engine, *transaction.Outpoint)) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	s := newReadyIdentityLookup(t)
	tx, _ := writerCertificate(t, identityHandleType, 61)
	event, op := identityEventPayload(t, tx)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var held atomic.Bool
	store := identitySpendEngineStore{Storage: s.writer.store, afterInsert: func(ctx context.Context, txid *chainhash.Hash) error {
		if *txid != op.Txid || !held.CompareAndSwap(false, true) {
			return nil
		}
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	eng, spend := identitySpendEngine(t, s, store, op)
	tagged := overlay.TaggedBEEF{Beef: event.AtomicBEEF, Topics: spend.Topics}
	done := make(chan error, 1)
	go func() {
		_, err := eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		done <- err
		close(done)
	}()
	defer func() { unblock(); <-done }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("original admission ended before insert barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := eng.Submit(ctx, spend, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	state, err := store.OutputState(writerIdentityTopic, op)
	require.NoError(t, err)
	require.Equal(t, storage.OutputAbsent, state)
	check(eng, op)

	// Model a historical primary from before the atomic applied fence existed.
	require.NoError(t, s.db.Delete([]byte("appl3:"+writerIdentityTopic+":"+op.Txid.String()), nil))
	_, err = eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	unblock()
	require.NoError(t, <-done)
	state, err = store.OutputState(writerIdentityTopic, op)
	require.NoError(t, err)
	require.Equal(t, storage.OutputLive, state)
	rows := identityWriterRows(t, s.db)
	suffix := keySuffix(op)
	require.Contains(t, rows, identityTombstonePrefix+suffix)
	require.JSONEq(t, `{"code":"replayed_after_spend"}`, rows[identityWithheldPrefix+suffix])
	require.NotContains(t, rows, identityItemPrefix+suffix)
	require.NotContains(t, rows, identityReversePrefix+suffix)
	query, err := json.Marshal(topics.IdentityLookupQuery{Outpoint: op.String()})
	require.NoError(t, err)
	answer, err := s.selectIdentity(ctx, &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: query})
	require.NoError(t, err)
	require.Empty(t, answer.Formulas)
	check(eng, op)
}

type identitySpendFaultDB struct {
	*leveldb.DB
	failKey string
	fail    bool
}

func (db *identitySpendFaultDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if db.fail && string(key) == db.failKey {
		return nil, errIdentityWriterTestIO
	}
	return db.DB.Get(key, opts)
}

func TestIdentitySpendEvidenceResolution(t *testing.T) {
	const unrelatedID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []string{"paired_rid", "unpaired_rid", "refused", "transient", "corrupt", "absent"} {
		t.Run(tc, func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, rec := writerCertificate(t, identityHandleType, 62)
			if tc == "refused" {
				outputs := make([]*transaction.TransactionOutput, 9)
				for i := range outputs {
					outputs[i] = tx.Outputs[0]
				}
				tx = overlaytest.SpendingTx(t, outputs...)
				_, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
				require.Equal(t, topics.Refused, verdict.Kind)
			}
			beef, op := writerBEEF(t, tx)
			require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
			require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
			rid, rvo, rgone := writerEvidenceKeys(t, s.writer, op)
			if tc != "paired_rid" {
				require.NoError(t, s.db.Delete([]byte(rvo), nil))
				if tc == "unpaired_rid" {
					putIdentityEventRow(t, s.db, rid, []byte(unrelatedID))
				} else {
					require.NoError(t, s.db.Delete([]byte(rid), nil))
				}
			}
			fault := &identitySpendFaultDB{DB: s.db, failKey: "beef3:" + op.Txid.String()}
			s.writer.store = storage.NewForBoot(fault)
			store := identitySpendEngineStore{Storage: s.writer.store}
			if tc == "transient" || tc == "paired_rid" {
				store.afterMark = func() { fault.fail = true }
			}
			if tc == "corrupt" {
				putIdentityEventRow(t, s.db, fault.failKey, []byte("corrupt"))
			}
			if tc == "absent" {
				require.NoError(t, s.db.Delete([]byte(fault.failKey), nil))
			}
			eng, spend := identitySpendEngine(t, s, store, op)
			before := identitySpendUnresolved.Load()
			_, err := eng.Submit(t.Context(), spend, engine.SubmitModeHistorical, nil)
			pending := identityPendingPrefix + keySuffix(op)
			if tc == "transient" {
				require.ErrorIs(t, err, errIdentityWriterTestIO)
				state, err := store.OutputState(writerIdentityTopic, op)
				require.NoError(t, err)
				require.Equal(t, storage.OutputSpent, state)
				rows := identityWriterRows(t, s.db)
				require.Contains(t, rows, pending)
				require.Contains(t, rows, identityItemPrefix+keySuffix(op))
				require.NotContains(t, rows, rgone)
				return
			}
			require.NoError(t, err)
			state, err := store.OutputState(writerIdentityTopic, op)
			require.NoError(t, err)
			require.Equal(t, storage.OutputAbsent, state)
			rows := identityWriterRows(t, s.db)
			switch tc {
			case "corrupt", "absent":
				require.Contains(t, rows, pending)
				require.NotContains(t, rows, rgone)
				require.Greater(t, identitySpendUnresolved.Load(), before)
			case "refused":
				require.NotContains(t, rows, pending)
				require.NotContains(t, rows, rgone)
				require.JSONEq(t, `{"code":"not_identity"}`, rows[identityWithheldPrefix+keySuffix(op)])
			default:
				require.NotContains(t, rows, pending)
				require.Contains(t, rows, rgone)
				require.NotContains(t, rows, identityGonePrefix+unrelatedID)
				require.NotContains(t, rows, rid)
			}
		})
	}
}
