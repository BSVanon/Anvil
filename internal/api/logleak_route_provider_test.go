package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func logLeakSiteDNSPath(t *testing.T, _ *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	domain := s.Path + ".example.org"
	sites := filepath.Join(t.TempDir(), "sites.conf")
	require.NoError(t, os.WriteFile(sites, []byte("domain "+domain+"\n"), 0600))
	calls := 0
	dns := stubSiteDNS{
		ip: func(_ context.Context, name string) ([]net.IPAddr, error) {
			calls++
			require.Equal(t, domain+".", name)
			if variant == "helper error" {
				return nil, &net.DNSError{Err: s.Upstream, IsNotFound: true}
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
		},
		txt: func(_ context.Context, name string) ([]string, error) {
			calls++
			require.Equal(t, "_ordfs."+domain+".", name)
			return nil, nil
		},
	}
	server := NewServer(ServerConfig{AuthToken: s.Form, Admin: AdminConfig{OperatorSitesFile: sites, SiteDNSLookup: dns}})
	t.Cleanup(server.Close)
	server.admin.siteDNS.interfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	tc := logLeakPathCase{target: "/admin/sites/" + domain + "/dns?fresh=1&probe=" + s.Query, status: 200, calls: 2,
		handler: server.Handler(), headers: http.Header{"Authorization": {"Bearer " + s.Form}}}
	tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
		require.Equal(t, "application/json", w.Header().Get("Content-Type"))
		var report siteDNSReport
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
		require.Equal(t, domain, report.Domain)
		if variant == "helper error" {
			require.Equal(t, "nxdomain", report.Error)
			require.Empty(t, report.A)
		} else {
			require.Empty(t, report.Error)
			require.Equal(t, []string{"192.0.2.1"}, report.A)
		}
	}
	return tc, &calls
}

func logLeakBroadcastPath(t *testing.T, server *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	beef := buildValidBEEF(t)
	tx, err := transaction.NewTransactionFromBEEF(beef)
	require.NoError(t, err)
	s.TxID = tx.TxID().String()
	calls := 0
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "/v1/tx", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		if variant == "helper error" {
			return nil, errors.New(s.Upstream)
		}
		return recoveryHTTPResponse(200, fmt.Sprintf(`{"txid":%q,"txStatus":"SEEN_ON_NETWORK"}`, s.TxID)), nil
	}))
	server.authToken = s.Form
	server.broadcaster = txrelay.NewBroadcaster(txrelay.NewMempool(), txrelay.NewARCClient("https://broadcast.example.org", ""), slog.Default())
	registerLogLeakBinaryRequest(s, beef)
	tc := logLeakPathCase{target: "/broadcast?arc=true&probe=" + s.Query, body: string(beef), status: 200, calls: 1,
		headers: http.Header{"Authorization": {"Bearer " + s.Form}, "Content-Type": {"application/octet-stream"}}}
	tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
		require.Equal(t, "application/json", w.Header().Get("Content-Type"))
		var result BroadcastResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, s.TxID, result.TxID)
		require.True(t, result.Mempool)
		require.NotNil(t, result.ARC)
		if variant == "helper error" {
			require.Equal(t, BroadcastStatusValidatedOnly, result.Status)
			require.Equal(t, &ARCStatus{Error: "transaction could not be submitted to ARC"}, result.ARC)
		} else {
			require.Equal(t, BroadcastStatusPropagated, result.Status)
			require.Equal(t, &ARCStatus{Submitted: true, TxStatus: "SEEN_ON_NETWORK"}, result.ARC)
		}
	}
	tc.checkLogs = func(t *testing.T, output testlog.Output) {
		require.Contains(t, output.AnvilLog, "mempool admit")
		txid := testlog.Sentinels{TxID: s.TxID}
		if found := txid.InOutput(output); len(found) != 0 {
			t.Errorf("client txid in broadcast log output: %v", found)
		}
	}
	return tc, &calls
}
