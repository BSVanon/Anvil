package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func completeFallbackHeaders(t *testing.T) *headers.Store {
	t.Helper()
	head, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	overlaytest.SeedFundingBlock(t, head)
	return head
}

func openCompleteFallbackEngine(t *testing.T, path string, head *headers.Store) (*engine.Engine, *leveldb.DB) {
	t.Helper()
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := storage.New(db)
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, LookupDB: db, HeadersStore: head, LookupIndexMarkerDir: path,
		IdentityLookup: bootTestIdentityLookup(t, store, db),
	})
	require.NoError(t, err)
	return eng, db
}

func checkCompleteFallback(t *testing.T, eng *engine.Engine, presentation, recovery string, exact *transaction.Outpoint, hashMatches, exactMatches []string) {
	t.Helper()
	selectors := []string{
		fmt.Sprintf(`{"presentationHash":%q}`, presentation),
		fmt.Sprintf(`{"recoveryHash":%q}`, recovery),
		fmt.Sprintf(`{"outpoint":%q}`, exact.String()),
	}
	runCompleteStoredRoutes(t, eng, selectors, func(t *testing.T, selector, wire string, w *httptest.ResponseRecorder) {
		want := hashMatches
		if selector == selectors[2] {
			want = exactMatches
		}
		actual := completeFallbackOutpoints(t, wire, w)
		require.Len(t, actual, len(want))
		for i, op := range actual {
			require.Equal(t, want[i], op)
		}
		require.Equal(t, strconv.Itoa(len(want)), w.Header().Get("X-Overlay-Total"))
		require.Equal(t, "false", w.Header().Get("X-Overlay-Complete"))
	})
}

func completeFallbackOutpoints(t *testing.T, wire string, w *httptest.ResponseRecorder) []string {
	t.Helper()
	switch wire {
	case "json":
		return decodeJSONLookupOutpoints(t, w)
	case "binary":
		return decodeBinaryLookupOutpoints(t, w)
	case "shim":
		return decodeShimLookupOutpoints(t, w)
	default:
		t.Fatalf("unknown lookup wire %q", wire)
	}
	return nil
}

func decodeJSONLookupOutpoints(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var outpoints []string
	var answer lookup.LookupAnswer
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	require.Equal(t, lookup.AnswerTypeOutputList, answer.Type)
	for _, item := range answer.Outputs {
		require.NotNil(t, item)
		tx, err := transaction.NewTransactionFromBEEF(item.Beef)
		require.NoError(t, err)
		require.Less(t, int(item.OutputIndex), len(tx.Outputs))
		require.NotNil(t, tx.Outputs[item.OutputIndex])
		outpoints = append(outpoints, fmt.Sprintf("%s.%d", tx.TxID(), item.OutputIndex))
	}
	return outpoints
}

func decodeBinaryLookupOutpoints(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var outpoints []string
	require.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	r := util.NewReader(w.Body.Bytes())
	count, err := r.ReadVarInt()
	require.NoError(t, err)
	for range count {
		txid, err := r.ReadBytes(32)
		require.NoError(t, err)
		vout, err := r.ReadVarInt()
		require.NoError(t, err)
		contextLen, err := r.ReadVarInt()
		require.NoError(t, err)
		require.Zero(t, contextLen)
		outpoints = append(outpoints, fmt.Sprintf("%s.%d", hex.EncodeToString(txid), vout))
	}
	beef, err := transaction.NewBeefFromBytes(r.Data[r.Pos:])
	require.NoError(t, err)
	for _, s := range outpoints {
		op, err := transaction.OutpointFromString(s)
		require.NoError(t, err)
		tx := beef.FindTransactionByHash(&op.Txid)
		require.NotNil(t, tx)
		require.Less(t, int(op.Index), len(tx.Outputs))
		require.NotNil(t, tx.Outputs[op.Index])
	}
	return outpoints
}

func decodeShimLookupOutpoints(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var outpoints []string
	var answer struct {
		Type    string
		Outputs []struct {
			Txid         string
			Vout         uint32
			OutputScript []byte
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	require.Equal(t, "output-list", answer.Type)
	for _, item := range answer.Outputs {
		require.NotEmpty(t, item.OutputScript)
		outpoints = append(outpoints, fmt.Sprintf("%s.%d", item.Txid, item.Vout))
	}
	return outpoints
}

func TestCompleteLookupFallbackHealthy(t *testing.T) {
	t.Cleanup(health.Default.Reset)
	eng, _ := openCompleteFallbackEngine(t, filepath.Join(t.TempDir(), "overlay"), completeFallbackHeaders(t))
	var indexed []string
	var exact *transaction.Outpoint
	for range 2 {
		tagged, op := completeStoredUMP(t)
		_, err := eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
		require.NoError(t, err)
		indexed = append(indexed, op.String())
		exact = op
	}
	checkCompleteFallback(t, eng, completePresentation, completeRecovery, exact, indexed, []string{exact.String()})
}

func TestCompleteLookupFallbackBothMarkersFail(t *testing.T) {
	checkCompleteFallbackRestart(t, false)
}

func TestCompleteLookupFallbackV3103Gap(t *testing.T) {
	checkCompleteFallbackRestart(t, true)
}

func checkCompleteFallbackRestart(t *testing.T, beforeMarkers bool) {
	t.Helper()
	t.Cleanup(health.Default.Reset)
	path := filepath.Join(t.TempDir(), "overlay")
	head := completeFallbackHeaders(t)
	tagged, unindexed := completeStoredUMP(t)
	var indexed string
	require.True(t, t.Run("write gap", func(t *testing.T) {
		eng, db := openCompleteFallbackEngine(t, path, head)
		good, op := completeStoredUMP(t)
		_, err := eng.Submit(t.Context(), good, engine.SubmitModeHistorical, nil)
		require.NoError(t, err)
		indexed = op.String()
		if beforeMarkers {
			// v3.10.3 could leave stored membership without an index row,
			// marker or completion debt after a failed notification.
			beef, _, txid, err := transaction.ParseBeef(tagged.Beef)
			require.NoError(t, err)
			ctx, store, topic := t.Context(), storage.New(db), topics.UMPTopicName
			require.NoError(t, store.InsertOutputs(ctx, topic, txid, []uint32{unindexed.Index}, nil, beef, nil))
			overlaytest.RemoveLegacyFailedPairCompletion(t, db, topic, txid)
			owed, err := store.HasOwed(topic, txid)
			require.NoError(t, err)
			require.False(t, owed)
			applied, err := store.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Topic: topic, Txid: txid})
			require.NoError(t, err)
			require.False(t, applied)
			require.False(t, health.Default.Snapshot().LookupIndexIncomplete)
			return
		}
		name := topics.UMPLookupServiceName
		service, ok := eng.GetLookupService(name)
		require.True(t, ok)
		fault := readOnlyOnAdmission{LookupService: service, db: db}
		info, err := os.Stat(path)
		require.NoError(t, err)
		defer func() { require.NoError(t, os.Chmod(path, info.Mode().Perm())) }()
		fault.afterReadOnly = func() { require.NoError(t, os.Chmod(path, 0500)) }
		eng.RegisterLookupService(name, fault)
		_, _ = eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
		require.False(t, health.Default.Snapshot().LookupIndexIncomplete)
		owed, err := storage.New(db).HasOwed(topics.UMPTopicName, &unindexed.Txid)
		require.NoError(t, err)
		require.True(t, owed)
	}))
	eng, db := openCompleteFallbackEngine(t, path, head)
	store := storage.New(db)
	topic, spent := topics.UMPTopicName, false
	out, err := store.FindOutput(t.Context(), unindexed, &topic, &spent, true)
	require.NoError(t, err)
	require.NotNil(t, out.Beef)
	marked, err := store.LookupIndexIncomplete(topic, path)
	require.NoError(t, err)
	require.False(t, marked)
	require.False(t, health.Default.Snapshot().LookupIndexIncomplete)
	checkCompleteFallback(t, eng, completePresentation, completeRecovery, unindexed,
		[]string{indexed, unindexed.String()}, []string{unindexed.String()})
}

func TestCompleteLookupFallbackWrongHashRows(t *testing.T) {
	t.Cleanup(health.Default.Reset)
	eng, db := openCompleteFallbackEngine(t, filepath.Join(t.TempDir(), "overlay"), completeFallbackHeaders(t))
	tagged, op := completeStoredUMP(t)
	_, err := eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	suffix := fmt.Sprintf(":%s:%d", op.Txid.String(), op.Index)
	wrongPresentation, wrongRecovery := strings.Repeat("c3", 32), strings.Repeat("d4", 32)
	batch := new(leveldb.Batch)
	batch.Delete([]byte("lk_users:pres:" + completePresentation + suffix))
	batch.Delete([]byte("lk_users:rec:" + completeRecovery + suffix))
	batch.Put([]byte("lk_users:item"+suffix), []byte(fmt.Sprintf(
		`{"presentation_hash":%q,"recovery_hash":%q,"admitted_at":1}`, wrongPresentation, wrongRecovery,
	)))
	batch.Put([]byte("lk_users:pres:"+wrongPresentation+suffix), nil)
	batch.Put([]byte("lk_users:rec:"+wrongRecovery+suffix), nil)
	require.NoError(t, db.Write(batch, nil))
	for _, hashes := range []struct {
		name, presentation, recovery string
		matches                      []string
	}{
		{"subject hashes", completePresentation, completeRecovery, nil},
		{"indexed hashes", wrongPresentation, wrongRecovery, []string{op.String()}},
	} {
		t.Run(hashes.name, func(t *testing.T) {
			checkCompleteFallback(t, eng, hashes.presentation, hashes.recovery, op, hashes.matches, []string{op.String()})
		})
	}
}
