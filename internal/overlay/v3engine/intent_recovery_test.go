package v3engine

import (
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func assertCleanAndUnsignaled(t *testing.T, service *declaredlookup.LookupService) {
	t.Helper()
	dirty, err := service.IsDirty()
	require.NoError(t, err)
	require.False(t, dirty)
	require.Empty(t, health.Default.Snapshot().DeclaredReindexSuggested)
}

func assertCleanAndOwed(t *testing.T, fixture *stallingEngine, service *declaredlookup.LookupService, txid *chainhash.Hash, pending int) {
	t.Helper()
	assertPending(t, service, pending)
	assertCleanAndUnsignaled(t, service)
	owed, err := fixture.store.HasOwed(commitDeclaredTopic, txid)
	require.NoError(t, err)
	require.True(t, owed)
	covered, err := service.HasCurrentCoverage()
	require.NoError(t, err)
	require.False(t, covered)
}

func TestCrashAfterStorageBeforeIndexLeavesWinningIntentForCompletion(t *testing.T) {
	for _, phase := range []string{"owed", "applied", "unfenced"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newStallingEngine(t)
			service := registeredDeclaredService(t, fixture.eng)
			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			winner, loser := fixtureIntentToken(1), fixtureIntentToken(2)
			require.NoError(t, service.PrepareTransitions(txid, winner, []uint32{0}, nil))
			require.NoError(t, service.PrepareTransitions(txid, loser, []uint32{0}, nil))

			if phase != "unfenced" {
				ctx := declaredlookup.WithIntentToken(t.Context(), winner)
				require.NoError(t, fixture.store.InsertOutputs(ctx, commitDeclaredTopic, txid, []uint32{0}, nil, beef, nil))
				if phase == "applied" {
					require.NoError(t, fixture.store.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{
						Topic: commitDeclaredTopic, Txid: txid,
					}))
				}
			}

			if phase == "unfenced" {
				// Without a stored output, these intents stay clean while
				// an unrelated transaction in the topic is still owed.
				otherBeef, _, otherTxid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 2))
				require.NoError(t, err)
				require.NoError(t, fixture.store.InsertOutputs(t.Context(), commitDeclaredTopic, otherTxid, nil, nil, otherBeef, nil))
				deferred, suggestions := restartDeclaredServices(t, fixture)
				restarted := deferred[commitDeclaredService]
				require.NotNil(t, restarted)
				dirty, err := restarted.IsDirty()
				require.NoError(t, err)
				require.False(t, dirty)
				require.False(t, suggestions[commitDeclaredTopic])
				assertPending(t, restarted, 2)
				require.NoError(t, fixture.store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{
					Topic: commitDeclaredTopic, Txid: otherTxid,
				}))
				fixture.store.BeginCompletionBoot()
				completionFor(fixture.eng).resumeOwedOnBoot(fixture.eng)
			}

			services, suggested := restartDeclaredServices(t, fixture)
			restarted := services[commitDeclaredService]
			require.NotNil(t, restarted)
			require.False(t, suggested[commitDeclaredTopic])
			dirty, err := restarted.IsDirty()
			require.NoError(t, err)
			require.False(t, dirty)
			wantPending := 0
			if phase == "owed" {
				wantPending = 1
			}
			assertPending(t, restarted, wantPending)
			covered, err := restarted.IsComplete()
			require.NoError(t, err)
			require.Equal(t, phase != "owed", covered)
		})
	}
}

func TestCompletionConfirmsDeclaredIntentForDeletedOutput(t *testing.T) {
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	fixture := newStallingEngine(t)
	registered, ok := fixture.eng.GetLookupService(commitDeclaredService)
	require.True(t, ok)
	service := installDeclaredFault(t, fixture.eng, faultAdmitted, 0)
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t,
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
	)
	beef, _, txid, err := transaction.ParseBeef(encodeFixtureBEEF(t, tx, true))
	require.NoError(t, err)
	token := fixtureIntentToken(1)
	require.NoError(t, service.PrepareTransitions(txid, token, []uint32{0, 1}, nil))
	ctx := declaredlookup.WithIntentToken(t.Context(), token)
	require.NoError(t, fixture.store.InsertOutputs(ctx, commitDeclaredTopic, txid, []uint32{0, 1}, nil, beef, nil))
	point := &transaction.Outpoint{Txid: *txid}
	require.NoError(t, fixture.store.DeleteOutput(ctx, point, commitDeclaredTopic))

	pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
	completion := completionFor(fixture.eng)
	require.Error(t, completion.CompleteOwed(t.Context(), fixture.eng, pair, false))
	assertCleanAndOwed(t, fixture, service, txid, 1)

	fixture.eng.RegisterLookupService(commitDeclaredService, registered)
	require.NoError(t, completion.CompleteOwed(t.Context(), fixture.eng, pair, false))
	assertPending(t, service, 0)
	covered, err := service.HasCurrentCoverage()
	require.NoError(t, err)
	require.True(t, covered)
	present, _, _, err := fixture.store.CompletionOutput(commitDeclaredTopic, point)
	require.NoError(t, err)
	require.False(t, present)
}
