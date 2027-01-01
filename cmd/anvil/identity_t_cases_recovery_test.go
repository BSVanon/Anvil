package main

import (
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func identityTProcessStops(t *testing.T, _ string) error {
	return identityTRecoveryCuts(t, faultStop, "RR3", "RR5")
}

func identityTFullDisk(t *testing.T, _ string) error {
	return identityTRecoveryCuts(t, faultFullDisk, "RR5", "RR5")
}

func identityTRecoveryCuts(t *testing.T, kind faultKind, goodRule, badRule string) error {
	f := newIdentityTFixture(t)
	conforming := f.tx(t, 11, true)
	refused := f.tx(t, 12, false)
	converted := f.tx(t, 37, true)
	good := identityTPoint(conforming, 0)
	bad := identityTPoint(refused, 0)
	kept := identityTPoint(converted, 0)
	absentTx := f.tx(t, 36, true)
	absent := identityTPoint(absentTx, 0)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f,
		identityTLegacyRow{tx: conforming, noItem: true},
		identityTLegacyRow{tx: refused}, identityTLegacyRow{tx: absentTx}, identityTLegacyRow{tx: converted})
	db := openIdentityEvidenceBootDB(t, dir)
	require.NoError(t, db.Delete([]byte("ovl3:"+identityTTopic+":"+bootIdentitySuffix(absent)), nil))
	require.NoError(t, db.Close())
	// Trace every boot write, including cleanup, reindexing and marker creation.
	checkBoot := func(t *testing.T, view faultView) error {
		t.Helper()
		require.Len(t, view.Lookup, 2*len(identityTLookups))
		return errors.Join(
			identityTExpectLookup(t, faultView{Lookup: view.Lookup[:2]}, 1, goodRule, good.String()),
			identityTExpectLookup(t, faultView{Lookup: view.Lookup[2:]}, 1, badRule),
			identityTExpectPage(view, badRule, good.String(), kept.String()),
			faultCheckRule(goodRule, "conversion lost a conforming engine output", view.Stored[0].Found && !view.Stored[0].Spent),
			faultCheckRule(badRule, "conversion deleted a nonconforming engine output", view.Stored[1].Found && !view.Stored[1].Spent))
	}
	boot := faultProcessAttempt{TraceBoot: true, Operation: "no-op"}
	var cleanBoot error
	bootCuts := faultSweep(t, faultSweepPlan[faultView]{
		SeedDir: dir, Attempt: boot, Kind: kind, AllowNoCuts: true,
		Observe: func(t *testing.T, dir string) faultView {
			n := newFaultNode(t, dir, nil, true)
			defer n.close()
			identityTAwaitPass(n)
			rows := bootIdentityRows(t, n.rt.overlayDir.DB())
			require.NotEmpty(t, rows[bootIdentityMarker])
			require.Contains(t, rows[bootIdentityMarker], `"rules":1`)
			require.NotContains(t, rows, string(identityTLegacyItemKey(absent)))
			require.NotContains(t, rows, "lk_identity:v2:wth:"+bootIdentitySuffix(good))
			bootIdentityRecord(t, n.rt.overlayDir.DB(), kept)
			return n.view([]faultQuery{identityTByPoint(t, good), identityTByPoint(t, bad)},
				[]faultWatch{{identityTTopic, good}, {identityTTopic, bad}}, identityTTopic)
		},
		CheckClean: func(t *testing.T, result faultProcessResult, _, after faultView) {
			require.Empty(t, result.Error)
			cleanBoot = checkBoot(t, after)
		},
		CheckCut: func(t *testing.T, replay faultReplay[faultView]) error {
			return checkBoot(t, replay.Replayed)
		},
	})

	// Live admission is measured on an already booted database. A cut
	// before the engine commits the output can legitimately leave it absent.
	liveDir := t.TempDir()
	n := newFaultNode(t, liveDir, nil, false)
	n.close()
	live := faultProcessFixture(t, conforming, []string{identityTTopic})
	live.Mode = engine.SubmitModeCurrent
	live.Watch = []faultAdmissionWatch{{Topic: identityTTopic, Index: good.Index}}
	type liveObservation struct {
		persisted faultStored
		view      faultView
	}
	var durableCuts int
	var cleanLive error
	liveCuts := faultSweep(t, faultSweepPlan[liveObservation]{
		SeedDir: liveDir, Attempt: live, Kind: kind,
		Observe: func(t *testing.T, dir string) liveObservation {
			store, closeStore := faultInterruptedStore(t, dir)
			persisted := faultReadStored(t, store, identityTTopic, good)
			closeStore()
			n := newFaultNode(t, dir, nil, true)
			defer n.close()
			identityTAwaitPass(n)
			view := n.view([]faultQuery{identityTByPoint(t, good)}, []faultWatch{{identityTTopic, good}}, identityTTopic)
			return liveObservation{persisted, view}
		},
		CheckClean: func(t *testing.T, result faultProcessResult, before, after liveObservation) {
			require.Empty(t, result.Error)
			require.False(t, before.persisted.Found)
			require.True(t, after.persisted.Found && after.persisted.Applied)
			cleanLive = identityTCheckRecovered(t, after.view, after.persisted, good, goodRule)
		},
		CheckCut: func(t *testing.T, replay faultReplay[liveObservation]) error {
			observed := replay.Replayed
			if observed.persisted.Found && replay.Step != faultSuccess {
				durableCuts++
			}
			check := identityTCheckRecovered(t, observed.view, observed.persisted, good, goodRule)
			if replay.Step == faultSuccess {
				stored := observed.view.Stored[0]
				check = errors.Join(check, faultCheckRule(goodRule, "committed admission did not survive restart",
					stored.Found && stored.Applied && !stored.Spent))
			}
			return check
		},
	})
	t.Logf("live-admission cuts with durable output before success: %d", durableCuts)
	return errors.Join(cleanBoot, bootCuts, cleanLive, liveCuts)
}

func identityTCheckRecovered(t *testing.T, view faultView, persisted faultStored, point transaction.Outpoint, rule string) error {
	t.Helper()
	require.Len(t, view.Stored, 1, "reopened storage observation")
	recovered := view.Stored[0]
	// Recovery may finish an interrupted admission. A durable output must
	// survive, and neither sweep commits a spend of that output.
	var points []string
	if persisted.Found || recovered.Found {
		points = []string{point.String()}
	}
	return errors.Join(
		faultCheckRule(rule, "durable admission was lost or marked spent without a spend",
			(!persisted.Found || recovered.Found) && !persisted.Spent && !recovered.Spent),
		identityTExpectLookup(t, view, 1, rule, points...), identityTExpectPage(view, rule, points...))
}
