package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestAdminWalletDepositRejectsCorruptReplayAmount(t *testing.T) {
	for _, tc := range []struct{ name, amount string }{
		{"mismatched", "100001"}, {"missing", ""}, {"null", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs, err := headers.NewTestStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { hs.Close() })
			key, err := ec.NewPrivateKey()
			require.NoError(t, err)
			dir := t.TempDir()
			var logs bytes.Buffer
			nw, err := anvilwallet.New(key.Wif(), dir, hs, nil, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, err)
			t.Cleanup(nw.Close)
			f := adminDepositWalletFixture(t, nw, hs, "SEEN_ON_NETWORK", false, "")
			first := f.deposit(t, f.args)
			require.Equal(t, http.StatusOK, first.Code, first.Body.String())

			path := filepath.Join(dir, "wallet-deposits.json")
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			var records map[string]map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(original, &records))
			require.JSONEq(t, "100000", string(records[f.txid]["satoshis"]))
			if tc.amount == "" {
				delete(records[f.txid], "satoshis")
			} else {
				records[f.txid]["satoshis"] = json.RawMessage(tc.amount)
			}
			corrupt, err := json.Marshal(records)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, corrupt, 0o600))

			for i := 0; i < 2; i++ {
				assertDepositCode(t, f.deposit(t, f.args), http.StatusServiceUnavailable, "ERR_DEPOSIT_UNAVAILABLE")
			}
			require.Equal(t, 1, strings.Count(logs.String(), "invalid wallet deposit record"))
			require.EqualValues(t, 1, f.walks.Load())
			require.EqualValues(t, depositTestSats, f.balance(t))
			written, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, corrupt, written)
		})
	}
}
