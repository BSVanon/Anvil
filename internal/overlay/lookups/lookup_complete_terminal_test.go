package lookups_test

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
)

type terminalCompleteLookup struct {
	pageFormulaLookup
	check lookupguard.PageCheck
}

func (s terminalCompleteLookup) LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return s.formulas, len(s.formulas), true, nil
}

func (s terminalCompleteLookup) LookupPageCheck() lookupguard.PageCheck { return s.check }

func TestLookupCompleteTerminalEncoders(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	trueScript := script.Script{script.OpTRUE}
	first := pageInsert(t, f, overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: &trueScript, Satoshis: 1,
	}), "tm_fixture")
	second := pageInsert(t, f, overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: &trueScript, Satoshis: 2,
	}), "tm_fixture")
	for _, wire := range []string{"json-complete", "binary", "legacy-complete"} {
		t.Run(wire, func(t *testing.T) {
			calls := 0
			service := terminalCompleteLookup{
				pageFormulaLookup: pageFormulaLookup{formulas: []lookup.LookupFormula{{Outpoint: first}, {Outpoint: second}}},
				check: func(_ context.Context, points []transaction.Outpoint) ([]bool, error) {
					calls++
					require.Equal(t, []transaction.Outpoint{*first, *second}, points)
					return []bool{false, true}, nil
				},
			}
			mux, _ := pageRoutes(f.Store, map[string]engine.LookupService{"ls_fixture": service}, nil)
			res := identityRequest(t, mux, wire, "ls_fixture", struct{}{}, "", false)
			require.Equal(t, []string{second.String()}, identityPoints(t, wire, res))
			require.Equal(t, 1, calls)
			require.Equal(t, "2", res.Header().Get(lookupguard.TotalHeader))
			require.Equal(t, "false", res.Header().Get(lookupguard.CompleteHeader))
			if wire == "binary" {
				r := util.NewReader(res.Body.Bytes())
				count, err := r.ReadVarInt()
				require.NoError(t, err)
				require.EqualValues(t, 1, count)
				_, err = r.ReadBytes(32)
				require.NoError(t, err)
				_, err = r.ReadVarInt()
				require.NoError(t, err)
				_, err = r.ReadVarInt()
				require.NoError(t, err)
				beef, err := transaction.NewBeefFromBytes(r.ReadRemaining())
				require.NoError(t, err)
				require.Nil(t, beef.FindTransactionByHash(&first.Txid))
			}
		})
	}
}
