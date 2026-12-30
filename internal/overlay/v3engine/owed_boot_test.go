package v3engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestBootSweepKeepsUnrelatedTopicReadable(t *testing.T) {
	var cfg *Config
	fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
	_, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
	require.NoError(t, err)
	db := fixture.storageDB
	topic := commitDeclaredTopic
	require.NoError(t, db.Put(fmt.Appendf(nil, "txi3:%s:%s:0", txid, topic), nil, nil))
	require.NoError(t, db.Put(fmt.Appendf(nil, "ovl3:%s:%s:0", topic, txid), []byte("live"), nil))
	parent := &transaction.Outpoint{Txid: *txid, Index: 1}
	require.NoError(t, db.Put(fmt.Appendf(nil, "txco3:%s", txid), parent.Bytes(), nil))
	require.NoError(t, db.Put(fmt.Appendf(nil, "ovl3:%s:%s:1", topic, txid), []byte("damaged"), nil))
	// Revision 3.2 repairs the sequence without blocking the atomic fence and debt batch.
	require.NoError(t, db.Put([]byte("oab:sequence"), []byte{0xff}, nil))
	cfg.Storage = storage.New(db)
	_, err = New(cfg)
	require.NoError(t, err)
	require.True(t, cfg.Storage.BeginCompletionClaim(topic)())
	require.True(t, cfg.Storage.BeginCompletionClaim()())
	entries, err := cfg.Storage.Abandonments()
	require.NoError(t, err)
	var classes []string
	for _, entry := range entries {
		classes = append(classes, entry.ErrorClass)
	}
	require.ElementsMatch(t, []string{storage.AbandonmentBookkeepingReset, storage.AbandonmentDamagedParent, storage.AbandonmentDamagedOutput}, classes)
	require.True(t, cfg.Storage.BeginCompletionClaim("tm_unrelated")())
}

func TestBootSweepWritesNoVersionMarker(t *testing.T) {
	fixture := newStallingEngine(t)
	has, err := fixture.storageDB.Has([]byte("completion:sweep:version"), nil)
	require.NoError(t, err)
	require.False(t, has)
}

func TestBootRetiresUnfencedDamagedIntents(t *testing.T) {
	for _, subject := range []string{"no-output", "stored-output"} {
		t.Run(subject, func(t *testing.T) {
			var cfg *Config
			fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
			appliedKey := fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, txid)
			if subject == "stored-output" {
				require.NoError(t, fixture.store.InsertOutputs(t.Context(), pair.Topic, txid, []uint32{0}, nil, beef, nil))
				require.NoError(t, fixture.storageDB.Delete(appliedKey, nil))
			}
			require.NoError(t, fixture.storageDB.Put(fmt.Appendf(nil, "owe:%s:%s", pair.Topic, txid), []byte{0xff}, nil))
			require.NoError(t, fixture.declaredService.PrepareTransitions(txid, fixtureIntentToken(1), []uint32{0}, nil))

			cfg.Storage = storage.New(fixture.storageDB)
			restarted, err := New(cfg)
			require.NoError(t, err)
			service := registeredDeclaredService(t, restarted)
			assertPending(t, service, 0)
			dirty, err := service.IsDirty()
			require.NoError(t, err)
			require.False(t, dirty)
			applied, err := fixture.store.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Topic: pair.Topic, Txid: txid})
			require.NoError(t, err)
			require.Equal(t, subject == "stored-output", applied)
		})
	}
}

func TestBootCompletesChildWithDamagedParent(t *testing.T) {
	for _, mode := range []string{"swept-mismatch", "swept-undecodable", "swept-bad-sequence", "already-owed", "doctor-repair"} {
		t.Run(mode, func(t *testing.T) {
			var cfg *Config
			fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			db, store := fixture.storageDB, fixture.store
			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			_, _, parentID, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 2))
			require.NoError(t, err)
			topic := commitDeclaredTopic
			child := &transaction.Outpoint{Txid: *txid}
			parent := &transaction.Outpoint{Txid: *parentID}
			require.NoError(t, store.InsertOutputs(t.Context(), topic, txid, []uint32{0}, []*transaction.Outpoint{parent, parent}, beef, nil))
			if mode == "swept-mismatch" || mode == "swept-undecodable" || mode == "swept-bad-sequence" {
				require.NoError(t, db.Delete(fmt.Appendf(nil, "appl3:%s:%s", topic, txid), nil))
				require.NoError(t, db.Delete(fmt.Appendf(nil, "owe:%s:%s", topic, txid), nil))
			}
			body := fmt.Appendf(nil, `{"txid":%q,"index":1,"topic":%q,"spent":true}`, parentID.String(), topic)
			if mode == "swept-undecodable" || mode == "swept-bad-sequence" {
				body = []byte{0xff}
			}
			if mode == "swept-bad-sequence" {
				require.NoError(t, db.Put([]byte("oab:sequence"), []byte{0xff}, nil))
			}
			require.NoError(t, db.Put(fmt.Appendf(nil, "ovl3:%s:%s:0", topic, parentID), body, nil))

			if mode == "doctor-repair" {
				require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
				assertIndexes(t, fixture.eng, commitDeclaredService, []byte(`{}`), child)
				require.True(t, store.BeginCompletionClaim(topic)())
			}
			for range 2 {
				cfg.Storage = storage.NewForBoot(db)
				restarted, err := New(cfg)
				require.NoError(t, err)
				assertIndexes(t, restarted, commitDeclaredService, []byte(`{}`), child)
				applied, err := cfg.Storage.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Topic: topic, Txid: txid})
				require.NoError(t, err)
				require.True(t, applied)
				require.True(t, cfg.Storage.BeginCompletionClaim(topic)())
				require.NoError(t, RepairOverlayCompletion(t.Context(), restarted))
				active, _, err := cfg.Storage.ActiveAbandonmentCounts()
				require.NoError(t, err)
				want := 1
				if mode == "swept-bad-sequence" {
					want++
				}
				require.Equal(t, want, active)
				lifetime, err := cfg.Storage.AbandonmentCount(topic)
				require.NoError(t, err)
				require.Equal(t, 1, lifetime)
				entries, err := cfg.Storage.Abandonments()
				require.NoError(t, err)
				require.Len(t, entries, want)
				require.Equal(t, storage.AbandonmentDamagedParent, entries[want-1].ErrorClass)
				if want == 2 {
					require.Equal(t, storage.AbandonmentBookkeepingReset, entries[0].ErrorClass)
				}
			}
		})
	}
}

func TestBootOwedIteratorFailureHoldsAllClaims(t *testing.T) {
	fixture := newStallingEngine(t)
	c := completionFor(fixture.eng)
	_, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
	require.NoError(t, err)
	require.NoError(t, c.store.InsertOutputs(t.Context(), "tm_owed", txid, nil, nil, nil, nil))
	c.store.BeginCompletionBoot()
	c.resumeOwedOnBootWithScan(fixture.eng, func(context.Context, func(storage.OwedPair, bool)) error {
		return errors.New("owed iterator failed")
	})
	require.Equal(t, 1, c.store.OwedCount()) // The later count iterator saw the owed row.
	for _, topics := range [][]string{nil, {commitDeclaredTopic}, {"tm_unrelated"}} {
		_, readable, current := c.store.BeginCompletionSnapshot(topics...)()
		require.False(t, readable)
		require.False(t, current)
		require.False(t, c.store.BeginCompletionClaim(topics...)())
	}
	c.resumeOwedOnBoot(fixture.eng)
	require.True(t, c.store.BeginCompletionClaim()())
}
