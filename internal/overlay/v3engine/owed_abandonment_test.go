package v3engine

import (
	"fmt"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestOwedUndecodableDropRechecksReplacementAndFence(t *testing.T) {
	for _, phase := range []string{"replacement", "unfenced", "damaged-and-fenced"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newStallingEngine(t)
			completion := completionFor(fixture.eng)
			service := registeredDeclaredService(t, fixture.eng)
			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
			token := fixtureIntentToken(1)
			ctx := declaredlookup.WithIntentToken(t.Context(), token)
			require.NoError(t, fixture.store.InsertOutputs(ctx, pair.Topic, txid, []uint32{0}, nil, beef, nil))
			key := fmt.Appendf(nil, "owe:%s:%s", pair.Topic, txid)
			body, err := fixture.storageDB.Get(key, nil)
			require.NoError(t, err)
			require.NoError(t, fixture.storageDB.Put(key, []byte{0xff}, nil))
			_, err = completion.readIdleOwed(pair)
			require.ErrorIs(t, err, storage.ErrUndecodableOwed)

			if phase == "replacement" {
				require.NoError(t, fixture.storageDB.Put(key, body, nil))
			}
			if phase == "unfenced" {
				require.NoError(t, fixture.storageDB.Delete(fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, txid), nil))
			}
			require.NoError(t, service.PrepareTransitions(txid, token, []uint32{0}, nil))
			require.NoError(t, completion.dropUndecodable(fixture.eng, pair))
			if phase == "damaged-and-fenced" {
				assertPending(t, service, 0)
			} else {
				assertPending(t, service, 1)
			}
			record, err := fixture.store.ReadOwed(pair)
			require.NoError(t, err)
			if phase == "replacement" {
				require.NotNil(t, record)
				require.Equal(t, token, *record.Intent)
			} else {
				require.Nil(t, record)
			}
		})
	}
}
