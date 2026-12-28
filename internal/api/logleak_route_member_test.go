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
	return func(t *testing.T, record func(int)) {
		for _, variant := range []string{"success", "helper error"} {
			t.Run(variant, func(t *testing.T) {
				logLeakMemberGASPCall(t, pattern, variant, node, record)
			})
		}
	}
}

func logLeakMemberGASPCall(t *testing.T, pattern, variant string, node bool, record func(int)) {
	t.Helper()
	id := "GT-7/" + pattern + "/" + variant
	s := testlog.For(id)
	capture := testlog.Start(t)
	tx := overlaytest.FundingTx()
	s.TxID = tx.TxID().String()
	storage := &logLeakOverlayStorage{t: t, tx: tx, wantTopic: s.Query}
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
	payload := json.RawMessage(fmt.Sprintf(`{"since":17,"limit":1,"after":%q}`, outpoint))
	want := fmt.Sprintf(`{"UTXOList":[{"txid":%q,"outputIndex":0,"score":0}],"since":0,"after":%q}`, s.TxID, outpoint)
	if node {
		failure = "node lookup failed"
		payload = json.RawMessage(fmt.Sprintf(`{"graphID":%q,"txid":%q,"outputIndex":0}`, outpoint, s.TxID))
		want = fmt.Sprintf(`{"graphID":%q,"rawTx":%q,"outputIndex":0,"proof":%q}`, outpoint, tx.Hex(), tx.MerklePath.Hex())
	}
	// The method-qualified registration and its outer mount share a path.
	// Keep their signed request targets distinct and count each real call.
	target := path
	if qualified {
		target += "?registration=method"
	}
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
	headers := &logLeakSignedHeaders{path: path}
	client := authhttp.New(memberWallet, authhttp.WithoutLogging(),
		authhttp.WithHttpClientTransport(headers.wrap(adminHandlerTransport{handler: server.Handler()})))
	status, body, responseHeaders := directAdminFetchResponse(t, client, method, target, payload,
		map[string]string{"Content-Type": "application/json", "X-BSV-Topic": s.Query})
	require.Equal(t, 1, storage.calls, "real member GASP helper calls")
	found := headers.findings(t, s, responseHeaders, serverID)
	if variant == "helper error" {
		require.Equal(t, http.StatusInternalServerError, status, body)
		requireLogLeakJSONEq(t, fmt.Sprintf(`{"status":"error","message":%q}`, failure), body)
		found = append(found, s.Find("body", body)...)
	} else {
		require.Equal(t, http.StatusOK, status, body)
		requireLogLeakJSONEq(t, want, body)
	}
	output, reply := splitLogLeakEngineOutput(capture.Finish())
	found = append(found, s.Find("log (Anvil reply)", reply)...)
	checkLogLeak(t, id, append(found, s.InOutput(output)...))
	if variant == "success" {
		record(storage.calls)
	}
}
