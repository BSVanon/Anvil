package v3engine

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestCompleteGenerationChangesWithIndex(t *testing.T) {
	fixture := newStallingEngine(t)
	tagged := buildUMPTaggedBEEF(t, bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), true)
	for _, tc := range []struct {
		name, topic string
		beef        []byte
	}{
		{topics.UMPLookupServiceName, topics.UMPTopicName, tagged.Beef},
		{commitDeclaredService, commitDeclaredTopic, encodeFixtureBEEF(t, overlaytest.SpendingTx(t,
			&transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1}), true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, ok := fixture.eng.GetLookupService(tc.name)
			require.True(t, ok)
			wrapped := raw.(detachedCompleteLookup)
			beef, _, txid, err := transaction.ParseBeef(tc.beef)
			require.NoError(t, err)
			require.NoError(t, fixture.store.InsertOutputs(t.Context(), tc.topic, txid, []uint32{0}, nil, beef, nil))
			event := &engine.OutputAdmittedByTopic{Topic: tc.topic, AtomicBEEF: tc.beef}
			begin := wrapped.complete.notifications().started
			require.NoError(t, wrapped.OutputAdmittedByTopic(t.Context(), event))
			require.Equal(t, begin+1, wrapped.complete.notifications().started)
			require.NoError(t, wrapped.OutputAdmittedByTopic(t.Context(), event))
			require.Equal(t, begin+1, wrapped.complete.notifications().started)
			point := &transaction.Outpoint{Txid: *txid}
			require.NoError(t, wrapped.OutputEvicted(t.Context(), point))
			require.Equal(t, begin+2, wrapped.complete.notifications().started)
			require.NoError(t, wrapped.OutputEvicted(t.Context(), point))
			require.Equal(t, begin+2, wrapped.complete.notifications().started)
		})
	}
}

func TestOwedLookupAgesOutByConsecutiveClassAndWindow(t *testing.T) {
	eng, _ := newTestEngine(t)
	store := completionFor(eng).store
	const service = topics.UMPLookupServiceName
	topic := topics.UMPTopicName
	point, beef := completeFixtureOutput(t, 1, 1)
	require.NoError(t, store.InsertOutputs(t.Context(), topic, &point.Txid, []uint32{0}, nil, beef, nil))
	raw, _ := eng.GetLookupService(service)
	oldClass, newClass := errclass.ErrRefused, errclass.ErrProxyNotAnswering
	failure := oldClass
	eng.RegisterLookupService(service, repairAdmissionProbe{raw, func(context.Context, *engine.OutputAdmittedByTopic) error {
		return failure
	}})
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	attempt := func(at time.Time, remains bool) {
		RetryOwedDue(t.Context(), eng, at)
		owed, err := store.HasOwed(topic, &point.Txid)
		require.NoError(t, err)
		require.Equal(t, remains, owed, "attempt at %v", at)
	}
	for i := range 7 {
		attempt(start.Add(4*time.Hour*time.Duration(i)), true)
	}
	failure = newClass
	start = start.Add(28 * time.Hour)
	for i := range 8 {
		attempt(start.Add(time.Hour*time.Duration(i)), true)
	}
	attempt(start.Add(24*time.Hour), false)
	entries, err := store.Abandonments()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, service, entries[0].Service)
	require.Equal(t, errclass.ClassProxyUnreachable, entries[0].ErrorClass)
	count, err := store.AbandonmentCount(topic)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestOwedHandlerContextErrorStaysTransient(t *testing.T) {
	for _, handlerErr := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(handlerErr.Error(), func(t *testing.T) {
			eng, _ := newTestEngine(t)
			c := completionFor(eng)
			const topic, service = topics.UMPTopicName, topics.UMPLookupServiceName
			point, beef := completeFixtureOutput(t, 1, 1)
			require.NoError(t, c.store.InsertOutputs(t.Context(), topic, &point.Txid, []uint32{0}, nil, beef, nil))
			raw, _ := eng.GetLookupService(service)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancelReplay, failHandler := true, true
			eng.RegisterLookupService(service, repairAdmissionProbe{raw, func(context.Context, *engine.OutputAdmittedByTopic) error {
				if cancelReplay {
					cancel()
				}
				if failHandler {
					return handlerErr
				}
				return nil
			}})
			pair := storage.OwedPair{Topic: topic, Txid: point.Txid}
			require.Error(t, c.CompleteOwed(ctx, eng, pair, false))
			record, err := c.store.ReadOwed(pair)
			require.NoError(t, err)
			require.Empty(t, record.Failures)
			cancelReplay = false
			start := time.Unix(3600, 0)
			for i := range 7 {
				RetryOwedDue(t.Context(), eng, start.Add(time.Hour*time.Duration(i)))
			}
			record, err = c.store.ReadOwed(pair)
			require.NoError(t, err)
			// Revision 3.3 treats handler context errors as transient even
			// when the replay context itself is live.
			require.Empty(t, record.Failures)
			RetryOwedDue(t.Context(), eng, start.Add(24*time.Hour))
			require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
			record, err = c.store.ReadOwed(pair)
			require.NoError(t, err)
			require.NotNil(t, record)
			require.Empty(t, record.Failures)
			require.False(t, c.store.BeginCompletionClaim(topic)())
			entries, err := c.store.Abandonments()
			require.NoError(t, err)
			require.Empty(t, entries)
			failHandler = false
			RetryOwedDue(t.Context(), eng, start.Add(25*time.Hour))
			record, err = c.store.ReadOwed(pair)
			require.NoError(t, err)
			require.Nil(t, record)
			require.True(t, c.store.BeginCompletionClaim(topic)())
		})
	}
}

func TestDiscoveryReplayDoesNotReviveRemovedAdvert(t *testing.T) {
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		t.Run(string(protocol), func(t *testing.T) {
			eng, _ := newTestEngine(t)
			c := completionFor(eng)
			topic, service := "tm_ship", "ls_ship"
			if protocol == overlay.ProtocolSLAP {
				topic, service = "tm_slap", "ls_slap"
			}
			raw, _ := eng.GetLookupService(service)
			node := newAdNode(t)
			lock, err := node.pd.Lock(t.Context(), [][]byte{[]byte(protocol), node.priv.PubKey().Compressed(),
				[]byte("https://fixture.example.test"), []byte("fixture")},
				wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(protocol.ID())},
				"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
			require.NoError(t, err)
			tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
			point := &transaction.Outpoint{Txid: *tx.TxID()}
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			require.NoError(t, c.store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, beef, nil))
			atomic, err := beef.AtomicBytes(tx.TxID())
			require.NoError(t, err)
			require.NoError(t, raw.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: topic, AtomicBEEF: atomic}))
			q := &lookup.LookupQuestion{Service: service, Query: []byte(`{"findAll":true}`)}
			eng.RegisterLookupService(service, repairAdmissionProbe{raw, func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
				require.NoError(t, c.store.DeleteOutput(ctx, point, topic))
				require.NoError(t, raw.OutputNoLongerRetainedInHistory(ctx, point, topic))
				require.NoError(t, raw.OutputAdmittedByTopic(ctx, event))
				answer, err := raw.Lookup(ctx, q)
				require.NoError(t, err)
				require.Empty(t, answer.Formulas, "stale replay reinserted the deleted discovery row")
				return nil
			}})
			require.NoError(t, c.CompleteOwed(t.Context(), eng, storage.OwedPair{Topic: topic, Txid: point.Txid}, false))
		})
	}
}

type updatingLookup struct {
	engine.LookupService
	update func()
}

func (s updatingLookup) Lookup(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	answer, err := s.LookupService.Lookup(ctx, q)
	s.update()
	return answer, err
}

func TestMessageBoxHydrationRechecksBudgetAfterProofUpdate(t *testing.T) {
	eng, _ := newTestEngineWith(t, func(cfg *Config) { cfg.Storage = storage.New(cfg.LookupDB) })
	store := completionFor(eng).store
	const service, topic = topics.MessageBoxLookupServiceName, topics.MessageBoxTopicName
	raw, _ := eng.GetLookupService(service)
	node := newAdNode(t)
	origin := []byte("https://fixture.example.test")
	lock, err := node.pd.Lock(t.Context(), [][]byte{node.priv.PubKey().Compressed(), origin},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "fixture record"},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	padding := script.Script(bytes.Repeat([]byte{script.OpTRUE}, int(peerhygiene.MaxAnswerBEEFBytes)-len(*lock)-280))
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1},
		&transaction.TransactionOutput{LockingScript: &padding, Satoshis: 1})
	thin := transaction.NewBeefV2()
	_, err = thin.MergeRawTx(tx.Bytes(), nil)
	require.NoError(t, err)
	atomic, err := thin.AtomicBytes(tx.TxID())
	require.NoError(t, err)
	require.Less(t, int64(len(atomic)), int64(peerhygiene.MaxAnswerBEEFBytes))
	require.NoError(t, store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, thin, nil))
	require.NoError(t, raw.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: topic, AtomicBEEF: atomic}))
	isTxid := true
	proof := [][]*transaction.PathElement{{{Hash: tx.TxID(), Txid: &isTxid}}}
	for range 10 {
		proof[len(proof)-1] = append(proof[len(proof)-1], &transaction.PathElement{Offset: 1, Hash: tx.TxID()})
		proof = append(proof, nil)
	}
	tx.MerklePath = transaction.NewMerklePath(100, proof[:len(proof)-1])
	grown, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	atomic, err = grown.AtomicBytes(tx.TxID())
	require.NoError(t, err)
	require.Greater(t, int64(len(atomic)), int64(peerhygiene.MaxAnswerBEEFBytes))
	q := &lookup.LookupQuestion{Service: service, Query: []byte(`{"identityKey":"` + node.identityHex() + `"}`)}
	selected, err := raw.Lookup(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, selected.Formulas, 1)
	eng.RegisterLookupService(service, updatingLookup{raw, func() {
		require.NoError(t, store.UpdateTransactionBEEF(t.Context(), tx.TxID(), grown))
	}})
	got, err := lookupguard.Lookup(t.Context(), eng, q, 0)
	require.NoError(t, err)
	require.Empty(t, got.Answer.Outputs)
	require.Equal(t, 1, got.Omitted)
}

func TestLookupHandlerErrorClasses(t *testing.T) {
	fixture := newStallingEngine(t)
	for _, pair := range [][2]string{
		{topics.IdentityLookupServiceName, topics.IdentityTopicName},
		{topics.UMPLookupServiceName, topics.UMPTopicName},
		{topics.KVStoreLookupServiceName, topics.KVStoreTopicName},
		{topics.UHRPLookupServiceName, topics.UHRPTopicName},
		{topics.MessageBoxLookupServiceName, topics.MessageBoxTopicName},
		{"ls_ship", "tm_ship"}, {"ls_slap", "tm_slap"}, {commitDeclaredService, commitDeclaredTopic},
	} {
		t.Run(pair[0], func(t *testing.T) {
			eng := fixture.eng
			if pair[0] == topics.IdentityLookupServiceName {
				eng, _ = newTestEngineWith(t, func(cfg *Config) {
					service, err := lookups.NewIdentityLookupService(cfg.Storage, cfg.LookupDB)
					require.NoError(t, err)
					require.NoError(t, service.RunIdentityEvidencePass(t.Context()))
					cfg.IdentityLookup = service
				})
			}
			raw, ok := eng.GetLookupService(pair[0])
			require.True(t, ok)
			_, err := lookupguard.Lookup(t.Context(), eng, &lookup.LookupQuestion{Service: pair[0], Query: []byte("{")}, 0)
			wantQuery, wantEvent := "lookup_query", "lookup_admission_beef"
			if pair[0] == commitDeclaredService {
				wantQuery, wantEvent = "invalid_query", "bad_declared_event"
			}
			require.Equal(t, wantQuery, errclass.ErrorClass(err))
			err = raw.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: pair[1], AtomicBEEF: []byte{0xff}})
			require.Equal(t, wantEvent, errclass.ErrorClass(err))
		})
	}
}
