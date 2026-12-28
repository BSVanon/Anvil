package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT8GR2GASP(t *testing.T) {
	t.Run("page", logLeakGASPPage)
	t.Run("cursor restart", logLeakGASPCursorRestart)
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
	testlog.Check(t, s.InOutput(capture.Finish()),
		testlog.Known{Finding: testlog.Finding{Surface: "log", Kind: "dot outpoint"}, Detail: "GASP skipped output", Owner: "G2a"},
		testlog.Known{Finding: testlog.Finding{Surface: "log", Kind: "upstream"}, Detail: "GASP item error text", Owner: "G2a"},
	)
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
	testlog.Check(t, s.InOutput(capture.Finish()),
		testlog.Known{Finding: testlog.Finding{Surface: "log", Kind: "upstream"}, Detail: "GASP cursor write error text", Owner: "G2a"},
	)
}
