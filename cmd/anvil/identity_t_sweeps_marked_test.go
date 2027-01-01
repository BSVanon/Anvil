package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityTBootSweepsRestoredMarkedItems(t *testing.T) {
	for _, name := range []string{"repeated_prune", "paired_unreadable_primary"} {
		t.Run(name, func(t *testing.T) {
			corrupt := name == "paired_unreadable_primary"
			n := newFaultNode(t, t.TempDir(), nil, true)
			f := newIdentityTFixture(t)
			o1, control := f.tx(t, 93, true), f.tx(t, 94, true)
			identityTAdmit(t, n, o1)
			n.close()
			db := openIdentityEvidenceBootDB(t, n.dir)
			if corrupt {
				out := *o1.Outputs[0]
				out.Satoshis++
				replay := overlaytest.SpendingTx(t, &out)
				// An orphan revokes the revelation while the other copy's pair stays.
				require.NoError(t, db.Close())
				n.boot()
				identityTAdmit(t, n, replay)
				n.close()
				db = openIdentityEvidenceBootDB(t, n.dir)
				pruneIdentityV3103(t, db, o1, replay)
				identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: o1, at: 1}, true)
			} else {
				pruneIdentityV3103(t, db, o1)
			}
			require.NoError(t, db.Close())
			n.boot()
			assertIdentityPruneWithheld(t, n.rt.overlayDir.DB(), o1)
			identityTAdmit(t, n, control)
			n.close()

			db = openIdentityEvidenceBootDB(t, n.dir)
			identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: o1, at: 1, corruptPrimary: corrupt}, true)
			if !corrupt {
				pruneIdentityV3103(t, db, o1)
				identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: control, noItem: true}, true)
			}
			controlRows := identityTRowsContaining(t, db, control.TxID().String())
			markedRows := identityTRowsContaining(t, db, o1.TxID().String())
			for key := range markedRows {
				if strings.HasPrefix(key, "lk_identity:item:") || strings.HasPrefix(key, "lk_identity:key:") || strings.HasPrefix(key, "lk_identity:crt:") {
					delete(markedRows, key)
				}
			}
			// The unreadable primary advances its existing unresolved tally on each boot.
			unresolved := "lk_identity:v2:uv:" + o1.TxID().String() + ":0"
			require.NoError(t, db.Close())

			check := func() {
				t.Helper()
				db := n.rt.overlayDir.DB()
				require.Equal(t, controlRows, identityTRowsContaining(t, db, control.TxID().String()))
				actual := identityTRowsContaining(t, db, o1.TxID().String())
				delete(actual, unresolved)
				require.Equal(t, markedRows, actual)
			}
			n.boot()
			check()

			n.journal = new(faultJournal)
			n.beforeOverlay = func(rt *nodeRuntime) {
				rt.runIdentityEvidencePass = func(service *lookups.IdentityLookupService) error {
					if !corrupt {
						n.journal.arm(faultNoFault, -1, nil)
					}
					err := service.RunIdentityEvidencePass(t.Context())
					if corrupt {
						n.journal.arm(faultNoFault, -1, nil)
					}
					return err
				}
			}
			n.restart()
			require.Empty(t, n.journal.disarm(), "no repeated deletions after convergence")
			require.Zero(t, n.rt.identityLookup.IdentityEvidenceStatus().Removed)
			check()
		})
	}
}

func identityTRowsContaining(t *testing.T, db *leveldb.DB, fragment string) map[string]string {
	t.Helper()
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	rows := make(map[string]string)
	for iter.Next() {
		key := string(iter.Key())
		if strings.Contains(key, fragment) {
			rows[key] = string(iter.Value())
		}
	}
	require.NoError(t, iter.Error())
	return rows
}
