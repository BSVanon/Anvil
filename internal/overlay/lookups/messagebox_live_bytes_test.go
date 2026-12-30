package lookups

import (
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestMessageBox_LookupMeasuresCurrentBEEF(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{name: "shrink", want: 2},
		{name: "grow", want: 1},
		{name: "positive_layout_size", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMessageBoxLookup(t)
			identity := mbIdentity(t)
			recipient := hex.EncodeToString(identity)
			other := mbBuildTx(t, identity, "https://other.example")
			otherPayload := mbPayload(t, s, other, 0)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), otherPayload))

			tx := overlaytest.SpendingTx(t, mbBuildTx(t, identity, "https://updated.example").Outputs...)
			full := mbPayload(t, s, tx, 0)
			thin := transaction.NewBeefV2()
			_, err := thin.MergeRawTx(tx.Bytes(), nil)
			require.NoError(t, err)
			thinStored, err := thin.Bytes()
			require.NoError(t, err)
			thinAtomic, err := thin.AtomicBytes(tx.TxID())
			require.NoError(t, err)
			require.Less(t, len(thinAtomic), len(full.AtomicBEEF))

			beefKey := []byte(mbStoredBEEFPrefix + tx.TxID().String())
			fullStored, err := s.db.Get(beefKey, nil)
			require.NoError(t, err)
			if tc.name == "grow" {
				require.NoError(t, s.db.Put(beefKey, thinStored, nil))
			}
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), full))

			capBytes := int64(len(otherPayload.AtomicBEEF) + len(thinAtomic))
			switch tc.name {
			case "shrink":
				require.NoError(t, s.db.Put(beefKey, thinStored, nil))
			case "grow":
				require.NoError(t, s.db.Put(beefKey, fullStored, nil))
			case "positive_layout_size":
				capBytes = int64(len(otherPayload.AtomicBEEF) + len(full.AtomicBEEF))
				primary := itemKey(mbItemPrefix, tx.TxID(), 0)
				body, err := s.db.Get(primary, nil)
				require.NoError(t, err)
				var rec messageboxRecord
				require.NoError(t, json.Unmarshal(body, &rec))
				rec.BEEFBytes = capBytes + 1
				body, err = json.Marshal(rec)
				require.NoError(t, err)
				require.NoError(t, s.db.Put(primary, body, nil))
				s = NewMessageBoxLookupService(s.db)
			}

			hits, err := s.currentRecords(recipient, "", 2, capBytes)
			require.NoError(t, err)
			require.Len(t, hits, tc.want)
			if tc.name == "grow" {
				selectedBytes := len(otherPayload.AtomicBEEF)
				if hits[0].op.Txid == *tx.TxID() {
					selectedBytes = len(full.AtomicBEEF)
				}
				require.LessOrEqual(t, int64(selectedBytes), capBytes)
			}
		})
	}
}
