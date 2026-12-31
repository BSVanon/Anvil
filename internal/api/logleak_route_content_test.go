package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type logLeakBlockSource struct {
	t     *testing.T
	hash  string
	err   error
	calls int
}

func (f *logLeakBlockSource) LookupCachedTx(string) (string, bool) { return "", false }
func (f *logLeakBlockSource) FetchTxFromBlock(_ string, hash string) (string, error) {
	f.calls++
	require.Equal(f.t, f.hash, hash)
	return "", f.err
}

func logLeakBootstrapPath(t *testing.T, _ *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	source := &logLeakBlockSource{t: t, hash: s.TxID, err: errors.New("not found in block")}
	srv := NewServer(ServerConfig{AuthToken: s.Form, P2PBlockSource: source})
	t.Cleanup(srv.Close)
	tc := logLeakPathCase{handler: srv.Handler(), target: "/bootstrap/block/" + s.TxID,
		status: 200, calls: 1, headers: http.Header{"Authorization": {"Bearer " + s.Form}},
		wantJSON: fmt.Sprintf(`{"status":"ok","block":%q,"cached":true,"message":"block cached, inscriptions now serveable"}`, s.TxID)}
	if variant == "helper error" {
		source.err = errors.New(s.Upstream)
		tc.status, tc.wantJSON = 502, ""
		tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
			require.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
			require.Equal(t, "block fetch failed\n", w.Body.String())
		}
	}
	return tc, &source.calls
}

type logLeakContentSource struct {
	t     *testing.T
	raws  map[string]string
	err   error
	calls int
}

func (f *logLeakContentSource) FetchRawTx(id string) (string, error) {
	f.calls++
	raw, found := f.raws[id]
	require.True(f.t, found, "unexpected inscription lookup %s", id)
	return raw, f.err
}

func logLeakInscriptionTx(t *testing.T, mime, body string) *transaction.Transaction {
	t.Helper()
	lock := &script.Script{script.OpFALSE, script.OpIF}
	require.NoError(t, lock.AppendPushData([]byte("ord")))
	require.NoError(t, lock.AppendOpcodes(script.Op1))
	require.NoError(t, lock.AppendPushData([]byte(mime)))
	require.NoError(t, lock.AppendOpcodes(script.Op0))
	require.NoError(t, lock.AppendPushData([]byte(body)))
	require.NoError(t, lock.AppendOpcodes(script.OpENDIF, script.OpTRUE))
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{SourceTXID: transaction.NewTransaction().TxID(), UnlockingScript: &script.Script{script.OpTRUE}})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock})
	return tx
}

func logLeakContentPath(directory bool) logLeakPathFixture {
	return func(t *testing.T, _ *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		const body = "fixture inscription"
		member := logLeakInscriptionTx(t, "text/plain", body)
		origin := member
		source := &logLeakContentSource{t: t, raws: map[string]string{member.TxID().String(): member.Hex()}}
		suffix, calls := "", 1
		if directory {
			origin = logLeakInscriptionTx(t, "ord-fs/json",
				fmt.Sprintf(`{%q:%q}`, s.Path+".txt", member.TxID().String()+"_0"))
			source.raws[origin.TxID().String()] = origin.Hex()
			suffix, calls = "/"+s.Path+".txt", 2
		}
		s.TxID = origin.TxID().String()
		srv := NewServer(ServerConfig{P2PTxSource: source})
		t.Cleanup(srv.Close)
		netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
			require.Contains(t, r.URL.Path, s.TxID)
			return recoveryHTTPResponse(502, s.Upstream), nil
		}))
		tc := logLeakPathCase{target: "/content/" + s.TxID + "_0" + suffix, status: 200, calls: calls, handler: srv.Handler(),
			check: func(t *testing.T, w *httptest.ResponseRecorder) {
				require.Equal(t, body, w.Body.String())
			}}
		if directory && variant == "success" {
			tc.successHeader = http.Header{"X-Site-Map": {s.TxID + "_0"}}
		}
		if variant == "helper error" {
			source.err = errors.New(s.Upstream)
			tc.status, tc.calls = 502, 1
			tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
				require.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
				require.Equal(t, "fetch failed\n", w.Body.String())
			}
		}
		return tc, &source.calls
	}
}
