package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestAdminWalletDepositUnconfirmedDuplicate(t *testing.T) {
	for _, status := range []string{"UNKNOWN", "STORED"} {
		t.Run(status, func(t *testing.T) {
			f := newAdminDepositFixtureWithStatusProbe(t, status, true, "")
			assertDepositCode(t, f.deposit(t, f.args), http.StatusServiceUnavailable, "ERR_DEPOSIT_UNAVAILABLE")
			require.Positive(t, f.walks.Load())
			require.Positive(t, f.probes.Load())
			require.Zero(t, f.balance(t))
		})
	}
}

func TestAdminWalletDepositConfirmedDuplicate(t *testing.T) {
	for _, status := range []string{"SEEN_ON_NETWORK", "MINED"} {
		t.Run(status, func(t *testing.T) {
			f := newAdminDepositFixtureWithStatusProbe(t, "STORED", true, status)
			rec := f.deposit(t, f.args)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Positive(t, f.probes.Load())
			require.EqualValues(t, depositTestSats, f.balance(t))
		})
	}
}

func TestAdminWalletDepositRemittanceWire(t *testing.T) {
	const canonicalPrefix = `"derivationPrefix":"YXBpLXByZWZpeA=="`
	const canonicalSuffix = `"derivationSuffix":"YXBpLXN1ZmZpeA=="`
	for _, tc := range []struct{ name, from, to string }{
		{"noncanonical padding bits", canonicalPrefix, `"derivationPrefix":"YXBpLXByZWZpeB=="`},
		{"newline", canonicalSuffix, `"derivationSuffix":"YXBpLXN1\nZmZpeA=="`},
		{"numeric array", canonicalPrefix, `"derivationPrefix":[97,112,105,45,112,114,101,102,105,120]`},
		{"missing index", `"outputIndex":0,`, ""},
		{"null index", `"outputIndex":0`, `"outputIndex":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
			body, err := json.Marshal(f.args)
			require.NoError(t, err)
			require.Contains(t, string(body), tc.from)
			modified := bytes.Replace(body, []byte(tc.from), []byte(tc.to), 1)
			rec := tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, string(modified))
			assertDepositCode(t, rec, http.StatusBadRequest, "ERR_DEPOSIT_INVALID")
			require.Zero(t, f.walks.Load())
			require.Zero(t, f.balance(t))
			rec = f.deposit(t, f.args)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, string(modified))
			assertDepositCode(t, rec, http.StatusBadRequest, "ERR_DEPOSIT_INVALID")
			require.EqualValues(t, 1, f.walks.Load())
		})
	}
}

func TestAdminWalletDepositLocalValidationBeforeProof(t *testing.T) {
	f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
	beef, subject, err := transaction.NewBeefFromAtomicBytes(f.args.Tx)
	require.NoError(t, err)
	require.Len(t, beef.BUMPs, 1)
	beef.BUMPs[0].BlockHeight++
	args := f.args
	args.Tx, err = beef.AtomicBytes(subject)
	require.NoError(t, err)
	args.Outputs = append([]sdk.InternalizeOutput(nil), args.Outputs...)
	args.Outputs[0].OutputIndex = 2
	assertDepositCode(t, f.deposit(t, args), http.StatusBadRequest, "ERR_DEPOSIT_INVALID")
	require.Zero(t, f.walks.Load())
	rec := f.deposit(t, f.args)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	args.Outputs[0].OutputIndex = 1
	assertDepositCode(t, f.deposit(t, args), http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
	require.EqualValues(t, 1, f.walks.Load())
}

func TestAdminWalletDepositTxWire(t *testing.T) {
	for _, encoding := range []string{"base64", "null byte"} {
		t.Run(encoding, func(t *testing.T) {
			f := newAdminDepositFixture(t, "SEEN_ON_NETWORK")
			body, err := json.Marshal(f.args)
			require.NoError(t, err)
			var request map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &request))

			if encoding == "base64" {
				request["tx"], err = json.Marshal(base64.StdEncoding.EncodeToString(f.args.Tx))
			} else {
				var tx []json.RawMessage
				require.NoError(t, json.Unmarshal(request["tx"], &tx))
				index := bytes.IndexByte(f.args.Tx, 0)
				require.GreaterOrEqual(t, index, 0)
				require.Equal(t, "0", string(tx[index]))
				tx[index] = json.RawMessage("null")
				request["tx"], err = json.Marshal(tx)
			}
			require.NoError(t, err)
			encoded, err := json.Marshal(request)
			require.NoError(t, err)
			rec := tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, string(encoded))
			assertDepositCode(t, rec, http.StatusBadRequest, "ERR_DEPOSIT_INVALID")
			require.Zero(t, f.walks.Load())
			require.Zero(t, f.balance(t))
			rec = f.deposit(t, f.args)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}
