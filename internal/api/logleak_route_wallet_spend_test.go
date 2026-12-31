package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakWalletScanProbe() logLeakCountedProbe {
	detailFields := []string{"address", "details.*.txid", "details.*.satoshis"}
	return logLeakMoneyProbe("/wallet/scan", logLeakWalletScan(""),
		logLeakMoneyVariant{"raw transaction failure", logLeakWalletScan("raw transaction"), detailFields},
		logLeakMoneyVariant{"proof failure", logLeakWalletScan("proof"), detailFields},
	)
}

func logLeakWalletScan(failedFetch string) logLeakMoneyFixture {
	return func(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
		srv, _, _ := logLeakNodeWallet(t, s.Form, t.TempDir())
		upstream := chainnet.Active().WhatsOnChainURL
		listURL := upstream + "/address/" + s.Address + "/unspent/all"
		poison := []byte(s.Upstream + " " + s.Address)
		responses := []*http.Response{pullResponse(http.StatusOK, []byte(`{"result":[]}`), -1)}
		urls := []string{listURL}
		want := fmt.Sprintf(`{"address":%q,"utxos_found":0,"internalized":0,"already_known":0,"errors":0,"total_satoshis":0}`, s.Address)
		values := map[string]string{"address": s.Address}
		if refused {
			responses[0] = pullResponse(http.StatusBadGateway, poison, -1)
		} else if failedFetch != "" {
			const satoshis, height = 73123, 11234
			lock, err := script.NewFromHex("51")
			require.NoError(t, err)
			tx := transaction.NewTransaction()
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: satoshis, LockingScript: lock})
			id := tx.TxID().String()
			s.RegisterExact("scan output txid", id)
			s.RegisterExact("scan output value", strconv.Itoa(satoshis))
			s.RegisterExact("scan output height", strconv.Itoa(height))
			values["details.*.txid"] = id
			values["details.*.satoshis"] = strconv.Itoa(satoshis)
			list := fmt.Sprintf(`{"result":[{"tx_hash":%q,"tx_pos":0,"value":%d,"height":%d}]}`, id, satoshis, height)
			responses[0] = pullResponse(http.StatusOK, []byte(list), -1)
			urls = append(urls, upstream+"/tx/"+id+"/hex")
			if failedFetch == "proof" {
				// The provider's raw transaction is upstream data: track it in every encoding.
				registerLogLeakBinaryRequest(s, tx.Bytes())
				responses = append(responses, pullResponse(http.StatusOK, []byte(tx.Hex()), -1))
				urls = append(urls, "https://wallet-provider.example/v1/tx/"+id, upstream+"/tx/"+id+"/proof/tsc")
				responses = append(responses, pullResponse(http.StatusBadGateway, poison, -1))
			}
			responses = append(responses, pullResponse(http.StatusBadGateway, poison, -1))
			want = fmt.Sprintf(`{"address":%q,"utxos_found":1,"internalized":0,"already_known":0,"errors":1,"total_satoshis":0,"details":[{"txid":%q,"vout":0,"satoshis":%d,"status":"error","error":%q}]}`, s.Address, id, satoshis, failedFetch+" unavailable")
		}
		providerCalls := new(atomic.Int32)
		netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, http.MethodGet, r.Method)
			i := int(providerCalls.Add(1)) - 1
			require.Less(t, i, len(urls), "provider calls")
			require.Equal(t, urls[i], r.URL.String())
			return responses[i], nil
		}))
		return logLeakMoneyCall{
			server: srv, body: fmt.Sprintf(`{"address":%q}`, s.Address), wantJSON: want,
			refusal: logLeakJSONContract(http.StatusInternalServerError, `{"code":"scan_failed","error":"wallet scan failed"}`).
				withHeaders(http.Header{"Access-Control-Allow-Origin": {"*"}}),
			refusalVisits: 1, visits: func() int { return int(providerCalls.Load()) },
			verify: func(t *testing.T, _ *httptest.ResponseRecorder) map[string]string {
				require.EqualValues(t, len(urls), providerCalls.Load())
				return values
			},
		}
	}
}

func logLeakWalletSpend(path string) logLeakMoneyFixture {
	return func(t *testing.T, s *testlog.Sentinels, refused bool) logLeakMoneyCall {
		srv, nw, hs := logLeakNodeWallet(t, s.Form, t.TempDir())
		arc := logLeakWalletARC(t, "")
		funding, fundingID := logLeakWalletPayment(t, s, hs, nw)
		_, err := nw.Wallet().InternalizeAction(t.Context(), funding, "anvil")
		require.NoError(t, err)
		require.EqualValues(t, logLeakWalletFunding, logLeakWalletBalance(t, nw))
		require.EqualValues(t, 1, arc.calls.Swap(0))

		key, _, _ := newKeyWallet(t)
		destination, err := script.NewAddressFromPublicKey(key.PubKey(), chainnet.Active().MainnetAddresses())
		require.NoError(t, err)
		lock, err := p2pkh.Lock(destination)
		require.NoError(t, err)
		const satoshis = 17893
		sats := strconv.Itoa(satoshis)
		s.RegisterExact("spend satoshis", sats)
		// The false option selects synchronous broadcasting for both action routes.
		args := sdk.CreateActionArgs{
			Description: s.Body, Labels: []string{s.Query},
			Outputs: []sdk.CreateActionOutput{{LockingScript: []byte(*lock), Satoshis: satoshis, OutputDescription: s.Path}},
			Options: &sdk.CreateActionOptions{AcceptDelayedBroadcast: new(false)},
		}
		var body string
		switch path {
		case "/wallet/create-action":
			s.RegisterExact("spend locking script", hex.EncodeToString(*lock))
			body = logLeakMarshal(t, args)
		case "/wallet/sign-action":
			args.Options.SignAndProcess = new(false)
			created, err := nw.Wallet().CreateAction(t.Context(), args, "anvil")
			require.NoError(t, err)
			require.NotNil(t, created.SignableTransaction)
			ref := created.SignableTransaction.Reference
			// The unsigned transaction the wallet generated during setup is tracked too.
			registerLogLeakBinaryRequest(s, created.SignableTransaction.Tx)
			s.RegisterExact("unsigned action description", s.Body)
			s.Body = base64.StdEncoding.EncodeToString(ref)
			registerLogLeakBinaryRequest(s, ref)
			body = logLeakMarshal(t, sdk.SignActionArgs{
				Reference: ref, Spends: map[uint32]sdk.SignActionSpend{},
				Options: &sdk.SignActionOptions{AcceptDelayedBroadcast: new(false)},
			})
		case "/wallet/send":
			s.RegisterExact("spend address", destination.AddressString)
			body = fmt.Sprintf(`{"to":%q,"satoshis":%d,"description":%q}`, destination.AddressString, satoshis, s.Body)
		default:
			t.Fatalf("unknown spend probe %s", path)
		}
		require.Zero(t, arc.calls.Load())
		call := logLeakMoneyCall{
			server: srv, body: body, refusal: logLeakWalletRefusal(),
			visits: func() int { return int(arc.calls.Load()) },
			verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
				require.EqualValues(t, 1, arc.calls.Load())
				tx := arc.tx.Load()
				require.NotNil(t, tx)
				require.Equal(t, fundingID, tx.Inputs[0].SourceTXID.String())
				require.Contains(t, tx.Outputs, &transaction.TransactionOutput{Satoshis: satoshis, LockingScript: lock})
				if path == "/wallet/send" {
					return logLeakWalletSendAnswer(t, s, w, tx, destination.AddressString, sats)
				}
				return logLeakWalletActionAnswer(t, s, w, tx)
			},
		}
		if !refused {
			// LOGGING_POLICY.md and BRIEF_G2A3B_W3_FIX3.md item 1 allow
			// this INFO txid for create-action, send and sign-action because
			// the node constructs the transaction observed at the broadcaster.
			call.sanctioned = func() logLeakSanctionedRecord {
				return logLeakSanctionedRecord{slog.LevelInfo, "wallet transaction admitted to mempool", "txid", arc.tx.Load().TxID().String()}
			}
		}
		return call
	}
}

func logLeakWalletActionAnswer(t *testing.T, s *testlog.Sentinels, w *httptest.ResponseRecorder, tx *transaction.Transaction) map[string]string {
	t.Helper()
	var answer struct{ Tx []byte }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	logLeakRequireWalletBEEF(t, tx, answer.Tx)
	id := tx.TxID().String()
	beef := base64.StdEncoding.EncodeToString(answer.Tx)
	registerLogLeakBinaryRequest(s, answer.Tx)
	requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"txid":%q,"tx":%q,"sendWithResults":[{"txid":%q,"status":"unproven"}]}`, id, beef, id))
	return map[string]string{"txid": id, "tx": beef, "sendWithResults.*.txid": id}
}

func logLeakWalletSendAnswer(t *testing.T, s *testlog.Sentinels, w *httptest.ResponseRecorder, tx *transaction.Transaction, to, sats string) map[string]string {
	t.Helper()
	var answer struct{ BEEF string }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	beef, err := hex.DecodeString(answer.BEEF)
	require.NoError(t, err)
	logLeakRequireWalletBEEF(t, tx, beef)
	registerLogLeakBinaryRequest(s, beef)
	id := tx.TxID().String()
	requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"txid":%q,"satoshis":%s,"to":%q,"status":"accepted","beef":%q}`, id, sats, to, answer.BEEF))
	return map[string]string{"txid": id, "satoshis": sats, "to": to, "beef": answer.BEEF}
}

func logLeakRequireWalletBEEF(t *testing.T, sent *transaction.Transaction, beef []byte) {
	t.Helper()
	subject, err := transaction.NewTransactionFromBEEF(beef)
	require.NoError(t, err)
	require.Equal(t, sent.Bytes(), subject.Bytes())
}
