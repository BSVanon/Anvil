package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/pkg/brc"
	"github.com/stretchr/testify/require"
)

func logLeakFinalSuccess(c *logLeakBoxCall, answer queueAnswer, status int, want string) {
	c.t.Helper()
	require.Equal(c.t, status, answer.code, string(answer.body))
	requireLogLeakJSONEq(c.t, want, string(answer.body))
	require.ElementsMatch(c.t, c.s.Find("body", want), c.s.Find("body", string(answer.body)))
	c.checkPrivacy(answer, nil)
	c.successHeader = answer.header
}

func logLeakFinalRefusal(c *logLeakBoxCall, answer queueAnswer, contract logLeakResponseContract, headers http.Header) {
	c.t.Helper()
	c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
	contract.withHeaders(headers).check(c.t, answer.code, answer.header, string(answer.body), c.s)
}

func logLeakOperatorHeaders(s testlog.Sentinels, media string) http.Header {
	return http.Header{"Authorization": {"Bearer " + s.Form}, "Content-Type": {media}}
}

func logLeakAdminTxWrite(method string) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		srv, folder := newAdminTxServer(t, c.s.Form, 1024)
		defer srv.Close()
		id := uint32(279527431)
		raw := adminTxTestRaw(id)
		txid := txsource.TxID(raw)
		c.s.RegisterExact("transaction locktime", fmt.Sprint(id))
		c.s.RegisterExact("raw folder transaction", hex.EncodeToString(raw))
		c.s.RegisterExact("folder transaction ID", txid)
		syncs := 0
		srv.admin.txSyncDir = func(path string) error {
			require.Equal(t, folder, path)
			syncs++
			if !success {
				return errors.New(c.s.Upstream)
			}
			return nil
		}
		path, media := "/admin/tx", "application/json"
		body := fmt.Sprintf(`{"txs":[%q]}`, hex.EncodeToString(raw))
		want := fmt.Sprintf(`{"txid":%q,"status":"written"}`, txid)
		if method == http.MethodPut {
			registerLogLeakBinaryRequest(&c.s, raw)
			path, media, body = path+"/"+txid, "application/octet-stream", string(raw)
		} else {
			want = "[" + want + "]"
		}
		answer := c.request(srv, nil, method, path, body, logLeakOperatorHeaders(c.s, media))
		require.Equal(t, 1, syncs, "transaction directory sync after writing the item")
		stored, err := txsource.NewFolderWriter(folder, 1024, 0).Check(txid)
		require.NoError(t, err)
		require.True(t, stored.Verified)
		if !success {
			logLeakFinalRefusal(c, answer, logLeakPublicError(503, "transaction folder unavailable"), brc31Headers.header(false))
			return 0
		}
		logLeakFinalSuccess(c, answer, http.StatusOK, want)
		return syncs
	})
}

func logLeakOverlayWrite(register bool) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		dir, err := overlay.NewDirectory(t.TempDir())
		require.NoError(t, err)
		key, identity, _ := newKeyWallet(t)
		c.s.RegisterExact("SHIP identity", identity)
		domain, topic := "https://"+c.s.Path+".example.org", c.s.Query
		path := "/overlay/deregister"
		body := fmt.Sprintf(`{"topic":%q,"identity_pub":%q}`, topic, identity)
		want := fmt.Sprintf(`{"deregistered":true,"topic":%q}`, topic)
		refusal := logLeakPublicError(500, "deregister error: leveldb: closed")
		const index = 319
		if register {
			script, _, err := brc.BuildSHIPScript(key, domain, topic)
			require.NoError(t, err)
			c.s.RegisterExact("SHIP script", hex.EncodeToString(script))
			c.s.RegisterExact("SHIP output index", fmt.Sprint(index))
			path = "/overlay/register"
			body = fmt.Sprintf(`{"script":%q,"txid":%q,"output_index":%d}`, hex.EncodeToString(script), c.s.TxID, index)
			want = fmt.Sprintf(`{"registered":true,"txid":%q}`, c.s.TxID)
			refusal = logLeakPublicError(422, "rejected: leveldb: closed")
		} else {
			require.NoError(t, dir.AddSHIPPeerFromGossip(identity, domain, "", "", topic))
		}
		// A different topic with the same identity must survive the write.
		require.NoError(t, dir.AddSHIPPeerFromGossip(identity, domain, "", "", c.s.Form))
		if success {
			defer dir.Close()
		} else {
			require.NoError(t, dir.Close())
		}
		srv := NewServer(ServerConfig{AuthToken: c.s.Form, OverlayDir: dir})
		defer srv.Close()
		answer := c.request(srv, nil, http.MethodPost, path, body, logLeakOperatorHeaders(c.s, "application/json"))
		if !success {
			logLeakFinalRefusal(c, answer, refusal, http.Header{"Access-Control-Allow-Origin": {"*"}})
			return 0
		}
		peers, err := dir.LookupSHIPByTopic(topic)
		require.NoError(t, err)
		if register {
			require.Len(t, peers, 1)
			require.Equal(t, c.s.TxID, peers[0].TxID)
			require.Equal(t, index, peers[0].OutputIndex)
			require.Equal(t, identity, peers[0].IdentityPub)
		} else {
			require.Empty(t, peers)
		}
		decoy, err := dir.LookupSHIPByTopic(c.s.Form)
		require.NoError(t, err)
		require.Len(t, decoy, 1)
		logLeakFinalSuccess(c, answer, http.StatusOK, want)
		return 1 // The measured request changed the real directory in its target topic.
	})
}

func logLeakAdminSubtree(t *testing.T, checks *logLeakProbeChecks) {
	for _, variant := range []string{"success", "helper error"} {
		checks.runStep(t, variant, variant != "success", func(t *testing.T) {
			row := checks.row
			row.fixture = logLeakAdminSubtreeFixture
			runLogLeakPathCase(t, checks.pattern, http.MethodGet, variant, row, false, checks)
		})
	}
}

type logLeakSubtreeStore struct {
	reports map[string]gateway.ScopeReport
	calls   int
	err     error
}

func (store *logLeakSubtreeStore) ScopeReport(_ context.Context, entry sitesfile.Entry, _ time.Duration) (gateway.ScopeReport, error) {
	store.calls++
	if report, ok := store.reports[entry.Value]; ok {
		return report, store.err
	}
	return gateway.ScopeReport{}, gateway.ErrSiteUnknown
}

func logLeakAdminSubtreeFixture(t *testing.T, server *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	domain, decoy := s.Path+".example.org", s.Body+".example.org"
	store := &logLeakSubtreeStore{reports: map[string]gateway.ScopeReport{
		decoy: {Entry: decoy, Origin: s.TxID + "_0"},
	}}
	server.authToken = s.Form
	server.SetGatewayScopeReporter(store)
	handler := server.Handler()
	tc := logLeakPathCase{
		target:  "/admin/sites/" + domain + "/scope?limit=1&probe=" + s.Query,
		headers: logLeakOperatorHeaders(*s, "application/json"),
		status:  http.StatusOK, calls: 1,
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, outer := server.Mux().Handler(r)
			_, inner := server.adminMux.Handler(r)
			require.Equal(t, "/admin/", outer)
			require.Equal(t, "GET /admin/sites/{entry}/scope", inner)
			handler.ServeHTTP(w, r)
		}),
	}
	logLeakFreshWrite(func(fresh string) {
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(fresh)))
		s.RegisterExact("fresh scope transaction", id)
		outpoint := id + "_0"
		s.RegisterExact("fresh scope outpoint", outpoint)
		report := gateway.ScopeReport{
			Entry: domain, Kind: "domain", Origin: outpoint, Latest: outpoint, Versions: []string{outpoint},
			Scope: gateway.ScopeReportScope{State: "complete", Total: 2, Outpoints: []string{outpoint, s.TxID + "_1"}},
		}
		store.reports[domain] = report
		tc.successValues = map[string]string{
			"entry": domain, "origin": outpoint, "latest": outpoint,
			"versions.*": outpoint, "scope.outpoints.*": outpoint, "scope.next": outpoint,
		}
		tc.wantJSON = logLeakBoxMarshal(t, adminSiteScopeResponse{
			Entry: domain, Kind: "domain", Origin: outpoint, Latest: outpoint, Versions: report.Versions,
			Scope: adminSiteScopeResult{State: "complete", TruncatedBy: []string{}, Total: 2, Outpoints: []string{outpoint}, Next: outpoint},
		})
	}).beforeRequest()
	if variant == "helper error" {
		store.err = errors.New(s.Upstream)
		tc.successValues = nil
		tc.status = http.StatusBadGateway
		tc.wantJSON = `{"status":"error","code":"site_unavailable","description":"Site scope is unavailable.","error":"Site scope is unavailable."}`
	}
	return tc, &store.calls
}
