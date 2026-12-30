package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/logaddr"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT8GR2GASP(t *testing.T) {
	t.Run("page", func(t *testing.T) {
		logLeakGASPPage(t)
		for _, mode := range []logaddr.Mode{logaddr.Off, logaddr.Prefix, logaddr.Full} {
			t.Run(mode.String(), func(t *testing.T) { logLeakGASPSHIPPage(t, mode) })
		}
	})
	t.Run("SHIP backoff", func(t *testing.T) {
		for _, mode := range []logaddr.Mode{logaddr.Off, logaddr.Prefix, logaddr.Full} {
			t.Run(mode.String(), func(t *testing.T) { logLeakGASPSHIPBackoff(t, mode) })
		}
	})
	t.Run("cursor restart", logLeakGASPCursorRestart)
}

func logLeakGASPSHIPBackoff(t *testing.T, mode logaddr.Mode) {
	s := testlog.For("GT-8/SHIP/backoff")
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	wantCursor := topScore(t, sourceStore)
	const host = "192.0.2.45:8443"
	const healthyHost = "198.51.100.17:9443"
	const userInfo = "backoff-user-sentinel:backoff-password-sentinel"
	path := "/" + s.Upstream + "/" + s.TxID + ".0"
	endpoint := "https://" + userInfo + "@" + host + path
	healthyEndpoint := "https://" + healthyHost
	target, store := newStandardSyncTarget(t)
	target.SyncConfiguration = map[string]engine.SyncConfiguration{
		memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1},
	}
	advert := syncTestAdvert(t, newFederationTestWallet(t), overlay.ProtocolSHIP, endpoint, memberSyncTestTopic)
	healthyAdvert := syncTestAdvert(t, newFederationTestWallet(t), overlay.ProtocolSHIP, healthyEndpoint, memberSyncTestTopic)
	target.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{advert, healthyAdvert},
	}}
	mux := canonicalGASPMux(source)
	var requests, healthyRequests int
	failing := http.StripPrefix(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != host {
			t.Errorf("dialed host = %q, want %q", r.URL.Host, host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests++
		if requests == 1 {
			if r.URL.Path != "/requestSyncResponse" {
				t.Errorf("first request path = %q, want /requestSyncResponse", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	client := syncHandlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == healthyHost {
			healthyRequests++
			_ = json.NewEncoder(w).Encode(gasp.InitialResponse{UTXOList: []*gasp.Output{}})
			return
		}
		failing.ServeHTTP(w, r)
	})}
	prev := logaddr.Current()
	logaddr.SetMode(mode)
	t.Cleanup(func() { logaddr.SetMode(prev) })
	capture := testlog.Start(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{scope: config.GASPPeersSHIP})
		backoff := newGASPSyncBackoff(60, 60)
		run := func() {
			require.NoError(t, syncStandardPeersOnce(ctx, target, client, slog.Default(), nil, backoff))
		}
		run()
		require.Equal(t, 1, requests)
		require.Equal(t, 1, healthyRequests)
		require.False(t, backoff.Allow(endpoint, memberSyncTestTopic))
		require.True(t, backoff.Allow(host, memberSyncTestTopic))
		run()
		require.Equal(t, 1, requests, "a skipped pull must send no requests")
		require.Equal(t, 2, healthyRequests, "the other peer must still be pulled")
		time.Sleep(2 * time.Minute)
		run()
		require.Greater(t, requests, 1)
		require.Equal(t, 3, healthyRequests)
		require.True(t, held(t, store, spend))
		require.False(t, backoff.Clear(endpoint, memberSyncTestTopic), "recovery must clear the original key")
		cursor, err := store.GetLastInteraction(ctx, endpoint, memberSyncTestTopic)
		require.NoError(t, err)
		require.Equal(t, wantCursor, cursor)
	})
	output := capture.Finish()
	testlog.Check(t, s.InOutput(output))
	require.NotContains(t, output.Log+output.Stdout+output.Stderr, "backoff-user-sentinel")
	require.NotContains(t, output.Log+output.Stdout+output.Stderr, "backoff-password-sentinel")
	wantPeer := map[logaddr.Mode]string{logaddr.Prefix: "192.0.2.0/24", logaddr.Full: host}[mode]
	attrs := " topic=" + memberSyncTestTopic
	for _, row := range []struct{ level, message, field string }{
		{"WARN", "GASP sync with peer made no progress; backing off", " error_class=other"},
		{"DEBUG", "GASP sync skipped; peer is backing off", ""},
		{"INFO", "GASP sync with peer recovered; backoff cleared", ""},
	} {
		t.Run(row.level, func(t *testing.T) {
			want := "level=" + row.level + ` msg="` + row.message + `"` + attrs
			for _, line := range strings.Split(output.AnvilLog, "\n") {
				if strings.Contains(line, `msg="`+row.message+`"`) && strings.Contains(line, row.field) {
					requireGASPPeerField(t, line, wantPeer)
					require.NotContains(t, line, healthyHost)
					require.NotContains(t, line, "198.51.100.0/24")
					if mode != logaddr.Full {
						require.NotContains(t, line, host)
					}
					require.Contains(t, line, want)
					require.NotContains(t, line, " error=")
					require.NotContains(t, line, "https://")
					return
				}
			}
			t.Errorf("missing diagnostic %q with field %q", want, row.field)
		})
	}
}

func requireGASPPeerField(t *testing.T, line, want string) {
	t.Helper()
	var peers []string
	for _, field := range strings.Fields(line) {
		if value, ok := strings.CutPrefix(field, "peer="); ok {
			peers = append(peers, value)
		}
	}
	if want == "" {
		require.Empty(t, peers, line)
	} else {
		require.Equal(t, []string{want}, peers, line)
	}
}

func logLeakGASPPage(t *testing.T) {
	s := testlog.For("GT-8/page")
	capture := testlog.Start(t)
	f := newTravFixture(t, 1)
	hash, err := chainhash.NewHashFromHex(s.TxID)
	require.NoError(t, err)
	removed := transaction.Outpoint{Txid: *hash}
	f.remote.roots = append(f.remote.roots, &gasp.Output{Txid: *hash, Score: 100})
	f.remote.errs[removed] = &util.HTTPError{StatusCode: http.StatusGone, Err: errors.New(s.Upstream)}
	err, _ = f.runStorage(t.Context(), t, f.storage)
	require.NoError(t, err)
	require.Positive(t, f.remote.asked[removed])
	require.True(t, f.storage.finalized[f.roots[0]])
	require.False(t, f.storage.finalized[removed])
	testlog.Check(t, s.InOutput(capture.Finish()))
}

func logLeakGASPSHIPPage(t *testing.T, mode logaddr.Mode) {
	source, sourceStore := newMemberSyncEngine(t, false)
	refused := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	wantCursor := topScore(t, sourceStore)
	s := testlog.For("GT-8/page/SHIP")
	s.TxID = refused.Txid.String()
	const host = "192.0.2.45"
	path := "/" + s.Upstream + "/" + refused.String()
	endpoint := "https://" + host + path
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, refusingManager{})
	target.SyncConfiguration = map[string]engine.SyncConfiguration{
		memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1},
	}
	advert := syncTestAdvert(t, newFederationTestWallet(t), overlay.ProtocolSHIP, endpoint, memberSyncTestTopic)
	target.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{advert},
	}}
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{scope: config.GASPPeersSHIP})
	mux := canonicalGASPMux(source)
	var since []float64
	var nodeRequests []int
	client := syncHandlerClient{handler: http.StripPrefix(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != host {
			t.Errorf("dialed host = %q, want %q", r.URL.Host, host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/requestSyncResponse":
			var request gasp.InitialRequest
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read page request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Errorf("decode page request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			since = append(since, request.Since)
			nodeRequests = append(nodeRequests, 0)
			if len(since) > 2 {
				t.Error("inclusive second page did not end the pull")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		case "/requestForeignGASPNode":
			if len(nodeRequests) == 0 {
				t.Error("node was requested before a page")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			nodeRequests[len(nodeRequests)-1]++
		}
		mux.ServeHTTP(w, r)
	}))}
	prev := logaddr.Current()
	logaddr.SetMode(mode)
	t.Cleanup(func() { logaddr.SetMode(prev) })
	capture := testlog.Start(t)
	require.NoError(t, syncStandardPeersOnce(ctx, target, client, slog.Default(), nil, newGASPSyncBackoff(60, 60)))
	output := capture.Finish()
	require.Equal(t, []float64{0, wantCursor}, since)
	for _, count := range nodeRequests {
		require.Positive(t, count)
	}
	require.False(t, held(t, targetStore, refused))
	cursor, err := targetStore.GetLastInteraction(ctx, endpoint, memberSyncTestTopic)
	require.NoError(t, err)
	require.Equal(t, wantCursor, cursor)
	testlog.Check(t, s.InOutput(output))
	require.NotEmpty(t, output.ExternalLog, "expected dependency records from the GASP pull")
	require.NotContains(t, output.ExternalLog, path)
	require.NotContains(t, output.ExternalLog, host)
	wantPeer := map[logaddr.Mode]string{logaddr.Prefix: "192.0.2.0/24", logaddr.Full: host}[mode]
	attrs := "topic=" + memberSyncTestTopic
	require.Contains(t, output.AnvilLog, `msg="Processing GASP page" `+attrs)
	require.Contains(t, output.AnvilLog, `msg="GASP sync completed" `+attrs)
	require.Equal(t, 2, strings.Count(output.AnvilLog, "GASP page items not admitted"))
	var processing int
	for _, line := range strings.Split(output.AnvilLog, "\n") {
		switch {
		case strings.Contains(line, `msg="Processing GASP page"`):
			requireGASPPeerField(t, line, wantPeer)
			require.Less(t, processing, len(since))
			require.Contains(t, line, " count=1 since="+strconv.FormatFloat(since[processing], 'g', -1, 64))
			processing++
		case strings.Contains(line, "GASP page items not admitted"):
			requireGASPPeerField(t, line, wantPeer)
			require.Contains(t, line, `msg="GASP page items not admitted"`)
			for _, want := range []string{"level=WARN", "topic=" + memberSyncTestTopic,
				"failed=1", "page=1", "first_error=other", "skipped_1=other"} {
				require.Contains(t, strings.Fields(line), want)
			}
		}
	}
	require.Equal(t, 2, processing)
}

type logLeakCursorStorage struct {
	*anvilstorage.Storage
	err    error
	writes int
}

func (s *logLeakCursorStorage) FindOutputs(_ context.Context, outpoints []*transaction.Outpoint, _ string, _ *bool, _ bool) ([]*engine.Output, error) {
	outputs := make([]*engine.Output, 0, len(outpoints))
	for _, outpoint := range outpoints {
		outputs = append(outputs, &engine.Output{Outpoint: *outpoint})
	}
	return outputs, nil
}

func (s *logLeakCursorStorage) UpdateLastInteraction(context.Context, string, string, float64) error {
	s.writes++
	return s.err
}

func logLeakGASPCursorRestart(t *testing.T) {
	s := testlog.For("GT-8/cursor")
	capture := testlog.Start(t)
	const peer = "https://peer.example.org"
	const topic = memberSyncTestTopic
	path := filepath.Join(t.TempDir(), "overlay")
	dir, err := anviloverlay.NewDirectory(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })
	store := anvilstorage.New(dir.DB())
	require.NoError(t, store.UpdateLastInteraction(t.Context(), peer, topic, 11))
	fault := &logLeakCursorStorage{Storage: store, err: errors.New(s.Upstream)}
	eng := &engine.Engine{Storage: fault}
	client := &gaspPeerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/requestSyncResponse" {
			t.Errorf("unexpected peer path: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req gasp.InitialRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply := &gasp.InitialResponse{UTXOList: []*gasp.Output{}}
		if req.Since == 11 {
			hash, _ := chainhash.NewHashFromHex(s.TxID)
			reply.UTXOList = append(reply.UTXOList, &gasp.Output{Txid: *hash, Score: 100})
		} else if req.Since != 100 {
			t.Errorf("unexpected peer cursor %v", req.Since)
		}
		_ = json.NewEncoder(w).Encode(reply)
	})}
	next, err := syncCanonicalGASPPages(t.Context(), eng, topic, peer, peer, peer, 1, 11, client, slog.Default(), gaspstatus.New(0))
	require.NoError(t, err)
	require.EqualValues(t, 100, next)
	require.Equal(t, 1, fault.writes)
	_, pages := client.take()
	require.Equal(t, 2, pages)

	require.NoError(t, dir.Close())
	reopened, err := anviloverlay.NewDirectory(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	durable, err := anvilstorage.New(reopened.DB()).GetLastInteraction(t.Context(), peer, topic)
	require.NoError(t, err)
	require.EqualValues(t, 11, durable)
	output := capture.Finish()
	testlog.Check(t, s.InOutput(output))
	require.NotContains(t, output.AnvilLog, "peer.example.org")
	require.Contains(t, output.AnvilLog, `msg="Failed to update last interaction" topic=`+topic+` error_class=other`)
}
