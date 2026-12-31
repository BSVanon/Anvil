package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func (f *logLeakOverlayStorage) FindMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBeef bool) ([]*engine.Output, error) {
	require.Equal(f.t, &transaction.Outpoint{Txid: *f.tx.TxID()}, after)
	return f.FindUTXOsForTopic(ctx, topic, since, limit, includeBeef)
}

func (f *logLeakOverlayStorage) GASPNodeSize(_ context.Context, txid *chainhash.Hash) (int64, int64, error) {
	require.Equal(f.t, f.tx.TxID(), txid)
	return int64(len(f.tx.Bytes())), int64(len(f.tx.MerklePath.Bytes())), nil
}

func logLeakMemberGASP(pattern string, node bool) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, variant := range []string{"success", "helper error"} {
			checks.runStep(t, variant, variant != "success", func(t *testing.T) {
				logLeakMemberGASPCall(t, pattern, variant, node, checks)
			})
		}
	}
}

func logLeakMemberGASPCall(t *testing.T, pattern, variant string, node bool, checks *logLeakProbeChecks) {
	t.Helper()
	id := "GT-7/" + pattern + "/" + variant
	s := testlog.For(id)
	capture := testlog.Start(t)
	tx := overlaytest.FundingTx()
	storage := &logLeakOverlayStorage{t: t, wantTopic: s.Query}
	if node {
		tx, storage.index = logLeakGASPNodeTx(), logLeakGASPIndex
	}
	s.TxID, storage.tx = tx.TxID().String(), tx
	if variant == "helper error" {
		storage.err = errors.New(s.Upstream)
	}
	handlers := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: storage}))
	_, serverID, serverWallet := newKeyWallet(t)
	_, memberID, memberWallet := newKeyWallet(t)
	outpoint := s.TxID + ".0"
	method, path, qualified := strings.Cut(pattern, " ")
	if !qualified {
		method, path = http.MethodPost, pattern
	}
	failure := "sync response failed"
	payload := json.RawMessage(fmt.Sprintf(`{"since":%d,"limit":1,"after":%q}`, logLeakGASPSince, outpoint))
	want := fmt.Sprintf(`{"UTXOList":[{"txid":%q,"outputIndex":0,"score":0}],"since":0,"after":%q}`, s.TxID, outpoint)
	if node {
		failure = "node lookup failed"
		index := fmt.Sprint(storage.index)
		outpoint = s.TxID + "." + index
		s.RegisterExact("GASP output index", index)
		payload = json.RawMessage(fmt.Sprintf(`{"graphID":%q,"txid":%q,"outputIndex":%d}`, outpoint, s.TxID, storage.index))
		want = fmt.Sprintf(`{"graphID":%q,"rawTx":%q,"outputIndex":%d,"proof":%q}`, outpoint, tx.Hex(), storage.index, tx.MerklePath.Hex())
	}
	s.RegisterExact("member GASP since", fmt.Sprint(logLeakGASPSince))
	target := logLeakMemberGASPTarget(path, qualified, s)
	countedTarget := func(handler http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.RequestURI(); got != target {
				t.Errorf("signed request for %s = %q, want %q", pattern, got, target)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			handler(w, r)
		})
	}
	server := NewServer(ServerConfig{Wallet: serverWallet, IdentityPub: serverID, MemberGASP: MemberGASPConfig{
		AllowedPeers: []string{memberID}, SyncResponse: countedTarget(handlers.MemberRequestSyncResponse),
		ForeignNode: countedTarget(handlers.MemberRequestForeignGASPNode),
	}})
	defer server.Close()
	handler := server.Handler()
	if checks.wrapHandler != nil {
		handler = checks.wrapHandler(server, handler)
	}
	headers := &logLeakSignedHeaders{path: path, t: t, sentinels: &s}
	client := authhttp.New(memberWallet, authhttp.WithoutLogging(),
		authhttp.WithHttpClientTransport(headers.wrap(adminHandlerTransport{handler: handler})))
	requestHeaders := map[string]string{"Content-Type": "application/json", "X-BSV-Topic": s.Query}
	status, body, responseHeaders := directAdminFetchResponse(t, client, method, target, payload, requestHeaders)
	require.Equal(t, 1, storage.calls, "real member GASP helper calls")
	found := headers.findings(t, s, responseHeaders, serverID)
	found = append(found, logLeakTrailerFindings(s, headers.trailers)...)
	if variant == "helper error" {
		logLeakJSONContract(http.StatusInternalServerError, fmt.Sprintf(`{"status":"error","message":%q}`, failure)).
			withHeaders(brc31Headers.header(false), logLeakAuthResponseHeaders...).check(t, status, headers.wire, body, s)
		found = append(found, s.Find("body", body)...)
	} else {
		require.Equal(t, http.StatusOK, status, body)
		requireLogLeakJSONEq(t, want, body)
	}
	output, reply := splitLogLeakEngineOutput(capture.Finish())
	found = append(found, s.Find("log (Anvil reply)", reply)...)
	checkLogLeak(t, id, append(found, s.InOutput(output)...))
	if variant == "success" {
		checks.success(t, headers.wire, storage.calls)
	}
}

func logLeakMemberGASPTarget(path string, qualified bool, s testlog.Sentinels) string {
	// The method-qualified registration and its outer mount share a path.
	// Keep their signed request targets distinct and count each real call.
	if qualified {
		path += "?registration=" + s.Query
	}
	return path
}
