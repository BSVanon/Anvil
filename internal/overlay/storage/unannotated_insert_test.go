package storage

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnannotatedInsertRows(t *testing.T) {
	store, db := newStore(t)
	beef, tx := sizedBeef(t, 29, 2)
	require.NoError(t, store.InsertOutputs(t.Context(), topicA, tx.TxID(), []uint32{0, 1}, nil, beef, nil))
	digest := sha256.New()
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	var publicSeq []byte
	for iter.Next() {
		switch string(iter.Key()) {
		case "seq:" + topicA:
			// The engine revision is outside the legacy row digest.
		case "pubseq3:" + topicA:
			publicSeq = append([]byte(nil), iter.Value()...)
		default:
			fmt.Fprintf(digest, "%x=%x\n", iter.Key(), iter.Value())
		}
	}
	require.NoError(t, iter.Error())
	require.Equal(t, []byte{0, 0, 0, 0, 0, 0, 0, 2}, publicSeq)
	require.Equal(t, "a4cb4e93f13a1f129eac6c5e08eafa2487c5d20180d859f3845a9d107894bbd4", fmt.Sprintf("%x", digest.Sum(nil)))
}
