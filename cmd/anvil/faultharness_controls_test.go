package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
)

func init() {
	registerFaultChildOperation("control", faultPlantedAttempt)
}

func faultPlantedAttempt(t *testing.T, node *faultNode, a faultProcessAttempt, transport *faultStepTransport) faultProcessResult {
	t.Helper()
	backing, err := levelstorage.OpenFile(filepath.Join(a.Dir, "control"), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backing.Close()) })
	db, err := leveldb.Open(faultDisk{Storage: backing, journal: node.journal}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	commit := func(sync bool) {
		require.NoError(t, db.Put([]byte("decision"), []byte("committed"), &opt.WriteOptions{Sync: sync}))
	}
	var plant string
	require.NoError(t, json.Unmarshal(a.Payload, &plant))
	switch plant {
	case "send-before-sync", "sync-before-send":
		commit(plant == "sync-before-send")
		_, tx, _, err := transaction.ParseBeef(a.BEEF)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.ARC+"/v1/tx", bytes.NewReader(tx.Bytes()))
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		if plant == "send-before-sync" {
			commit(true)
		}
	case "deferred-commit", "commit-before-success":
		if plant == "deferred-commit" {
			defer commit(true)
			_ = node.journal.step(faultReady)
		} else {
			commit(true)
			_ = node.journal.step(faultReady)
		}
	default:
		t.Fatalf("unknown fault control %q", plant)
	}
	return faultProcessResult{}
}

func TestFaultHarnessFaultControls(t *testing.T) {
	for _, tc := range []struct {
		plant string
		fault faultKind
		cut   faultStep
		lost  bool
	}{
		{"send-before-sync", faultPowerLoss, "after ARC send", true},
		{"sync-before-send", faultPowerLoss, "after ARC send", false},
		{"deferred-commit", faultStop, faultReady, true},
		{"commit-before-success", faultStop, faultReady, false},
	} {
		t.Run(tc.plant, func(t *testing.T) {
			net := newFaultNetwork(t)
			tx := faultNeutralTx(t)
			attempt := faultProcessFixture(t, tx, nil)
			attempt.ARC, attempt.Operation = net.arcURL, "control"
			payload, err := json.Marshal(tc.plant)
			require.NoError(t, err)
			attempt.Payload = payload
			clean := attempt.run(t, t.TempDir(), faultNoFault, 0, nil)
			cut := slices.Index(clean.Steps, tc.cut) + 1
			require.Positive(t, cut)
			require.Contains(t, clean.Steps, faultAfterWrite)
			dir := t.TempDir()
			attempt.run(t, dir, tc.fault, cut, clean.Steps)
			db, err := leveldb.OpenFile(filepath.Join(dir, "control"), &opt.Options{ReadOnly: true})
			require.NoError(t, err)
			defer db.Close()
			got, err := db.Has([]byte("decision"), nil)
			require.NoError(t, err)
			require.Equal(t, !tc.lost, got)
			if tc.fault == faultPowerLoss {
				require.Equal(t, 2, net.count("arc-send", tx), "each attempt must actually send")
			}
		})
	}
}
