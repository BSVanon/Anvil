package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func faultNeutralTx(t *testing.T) *transaction.Transaction {
	t.Helper()
	other, admitted := script.Script{script.OpFALSE}, script.Script{script.OpTRUE}
	return overlaytest.SpendingTx(t,
		&transaction.TransactionOutput{LockingScript: &other},
		&transaction.TransactionOutput{LockingScript: &admitted, Satoshis: 1000},
	)
}

func TestFaultHarnessRuntimeTrace(t *testing.T) {
	suite := newFaultSuite(t, nil)
	suite.run("live", []string{"neutral"}, []string{"replay-boundary"}, func(t *testing.T, _ string) error {
		dir := t.TempDir()
		const topic, other = "tm_neutral", "tm_other"
		faultWriteDeclaration(t, dir, topic, []byte(acceptanceDeclaration("51")))
		otherDeclaration := strings.NewReplacer(topic, other, "ls_neutral", "ls_other").Replace(acceptanceDeclaration("52"))
		faultWriteDeclaration(t, dir, other, []byte(otherDeclaration))
		network := newFaultNetwork(t)
		node := newFaultNode(t, dir, network, true)
		node.close()

		tx := faultNeutralTx(t)
		point := transaction.Outpoint{Txid: *tx.TxID(), Index: 1}
		watch := faultWatch{topic, point}
		queries := []faultQuery{{"ls_neutral", json.RawMessage(`{}`)}}
		attempt := faultProcessFixture(t, tx, []string{other, topic})
		attempt.Route = "/submit"
		attempt.Mode = engine.SubmitModeCurrent
		attempt.Watch = []faultAdmissionWatch{{Topic: topic, Index: point.Index}}
		attempt.ARC = network.arcURL
		attempt.SHIP = network.shipServer(t, topic, func(name string, sent *transaction.Transaction) []uint32 {
			if name == topic && sent.TxID().String() == tx.TxID().String() {
				return []uint32{point.Index}
			}
			return nil
		})

		type observation struct {
			persisted faultStored
			view      faultView
		}
		var firstWrite int
		return faultSweep(t, faultSweepPlan[observation]{
			SeedDir: dir, Attempt: attempt, Kind: faultStop, Network: network,
			Observe: func(t *testing.T, dir string) observation {
				store, closeStore := faultInterruptedStore(t, dir)
				persisted := faultReadStored(t, store, watch.topic, watch.point)
				closeStore()
				node := newFaultNode(t, dir, nil, true)
				defer node.close()
				return observation{persisted, node.view(queries, []faultWatch{watch}, topic)}
			},
			CheckClean: func(t *testing.T, result faultProcessResult, before, after observation) {
				require.Equal(t, http.StatusOK, result.Status)
				for _, step := range []faultStep{faultBeforeWrite, faultAfterWrite,
					faultAdmission, "after ARC send", "after SHIP send", faultSuccess} {
					require.Contains(t, result.Steps, step)
				}
				firstWrite = slices.Index(result.Steps, faultBeforeWrite) + 1
				require.False(t, before.persisted.Found)
				require.True(t, after.persisted.Found)
				require.True(t, after.persisted.Applied)
				for _, response := range after.view.Lookup {
					require.Equal(t, http.StatusOK, response.Status)
					require.Equal(t, 1, faultLookupCount(t, response))
				}
				require.Equal(t, []string{point.String()}, after.view.Pages[0].Outpoints)
			},
			CheckCut: func(t *testing.T, replay faultReplay[observation]) error {
				got := replay.Replayed.view.durableDigest(t)
				switch {
				case replay.Cut <= firstWrite:
					return faultCheckRule("replay-boundary", "view changed before the first journal write",
						got == replay.Before.view.durableDigest(t) && !replay.Replayed.persisted.Found)
				case replay.Step == faultSuccess:
					return faultCheckRule("replay-boundary", "success did not survive reopen",
						got == replay.Clean.view.durableDigest(t) && replay.Replayed.persisted.Found && replay.Replayed.persisted.Applied)
				default:
					return nil
				}
			},
			CheckSends: func(t *testing.T, steps []faultStep, events []faultEvent) {
				var expected []faultEvent
				for _, send := range []struct {
					step faultStep
					kind string
				}{{"after ARC send", "arc-send"}, {"after SHIP send", "ship-send"}} {
					if slices.Contains(steps, send.step) {
						expected = append(expected, faultEvent{send.kind, tx.TxID().String()})
					}
				}
				faultAssertSweepSends(t, expected, events)
			},
		})
	})
}

func init() {
	registerFaultChildOperation("no-op", func(*testing.T, *faultNode, faultProcessAttempt, *faultStepTransport) faultProcessResult {
		return faultProcessResult{}
	})
}

func TestFaultHarnessBootTrace(t *testing.T) {
	const topic, seed = "tm_neutral", 0x11
	dir := t.TempDir()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	putLegacy(t, db, legacyKey(topic, seed, 0), legacyValue(seed, topic))
	require.NoError(t, db.Close())

	var eligible []int
	var checked []int
	err = faultSweep(t, faultSweepPlan[bool]{
		SeedDir: dir,
		Attempt: faultProcessAttempt{Operation: "no-op", TraceBoot: true},
		Kind:    faultFullDisk,
		Observe: func(t *testing.T, dir string) bool {
			db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), &opt.Options{ReadOnly: true})
			require.NoError(t, err)
			defer db.Close()
			return hasKey(t, db, v3Key(topic, seed, 0))
		},
		CheckClean: func(t *testing.T, result faultProcessResult, before, after bool) {
			require.False(t, before)
			require.True(t, after, "boot must convert the legacy row")
			require.Contains(t, result.Steps, faultBeforeWrite)
			require.Contains(t, result.Steps, faultBeforeSync)
			for i, step := range result.Steps {
				if step == faultBeforeWrite || step == faultBeforeSync {
					eligible = append(eligible, i+1)
				}
			}
		},
		CheckCut: func(t *testing.T, replay faultReplay[bool]) error {
			checked = append(checked, replay.Cut)
			if replay.Cut == eligible[0] {
				require.True(t, replay.Result.BootCut, "the conversion write should fail the boot")
				require.False(t, replay.Replayed, "the first cut should prevent conversion")
			}
			return nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, eligible, checked)
}

func TestFaultHarnessEmptySweep(t *testing.T) {
	plan := faultSweepPlan[struct{}]{
		SeedDir:    t.TempDir(),
		Attempt:    faultProcessAttempt{Operation: "no-op"},
		Kind:       faultFullDisk,
		Observe:    func(*testing.T, string) struct{} { return struct{}{} },
		CheckClean: func(*testing.T, faultProcessResult, struct{}, struct{}) {},
		CheckCut: func(t *testing.T, _ faultReplay[struct{}]) error {
			t.Fatal("a no-op trace should have no eligible disk cuts")
			return nil
		},
	}
	t.Run("reject", func(t *testing.T) {
		require.ErrorContains(t, faultSweep(t, plan), "no eligible cut steps")
	})
	t.Run("allow", func(t *testing.T) {
		plan.AllowNoCuts = true
		require.NoError(t, faultSweep(t, plan))
	})
}
