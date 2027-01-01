package api

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const completePresentation = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
const completeRecovery = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"

func completeStoredUMP(t *testing.T) (overlay.TaggedBEEF, *transaction.Outpoint) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	signer, err := wallet.NewCompletedProtoWallet(key)
	require.NoError(t, err)
	fields := [][]byte{
		make([]byte, 16), make([]byte, 80), make([]byte, 80), make([]byte, 80),
		make([]byte, 32), make([]byte, 32), bytes.Repeat([]byte{0xa1}, 32), bytes.Repeat([]byte{0xb2}, 32),
		make([]byte, 32), make([]byte, 32), make([]byte, 32),
	}
	lock, err := (&pushdrop.PushDrop{Wallet: signer}).Lock(t.Context(), fields,
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "user management"},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}, false, false, pushdrop.LockBefore)
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	beef, err := tx.BEEF()
	require.NoError(t, err)
	return overlay.TaggedBEEF{Beef: beef, Topics: []string{topics.UMPTopicName}}, &transaction.Outpoint{Txid: *tx.TxID()}
}

func completeStoredRoutes(eng *engine.Engine) *http.ServeMux {
	mux := http.NewServeMux()
	canonical := v3engine.NewHandlers(eng)
	shim := &legacyshim.Shim{Engine: eng, Parsers: legacyshim.BuiltinParsers(), ServiceTopics: legacyshim.BuiltinServiceTopics()}
	tracker := gaspstatus.New(60)
	tracker.MarkEnabled()
	tracker.RecordTopicSuccess(topics.UMPTopicName)
	readiness := &gaspstatus.LookupReadiness{Tracker: tracker, ServiceTopics: shim.ServiceTopics}
	canonical.TopicSync, shim.TopicSync = readiness, readiness
	mux.HandleFunc("/lookup", canonical.Lookup)
	mux.HandleFunc("/overlay/query", shim.Query)
	return mux
}

func checkCompleteStoredRoutes(t *testing.T, eng *engine.Engine, selectors []string, total, complete string) {
	t.Helper()
	runCompleteStoredRoutes(t, eng, selectors, func(t *testing.T, _, _ string, w *httptest.ResponseRecorder) {
		require.Equal(t, total, w.Header().Get("X-Overlay-Total"))
		require.Equal(t, complete, w.Header().Get("X-Overlay-Complete"))
	})
}

func runCompleteStoredRoutes(t *testing.T, eng *engine.Engine, selectors []string, check func(*testing.T, string, string, *httptest.ResponseRecorder)) {
	t.Helper()
	mux := completeStoredRoutes(eng)
	for _, selector := range selectors {
		for _, wire := range []struct {
			name, path string
			binary     bool
		}{
			{"json", "/lookup", false},
			{"binary", "/lookup", true},
			{"shim", "/overlay/query", false},
		} {
			t.Run(selector+"/"+wire.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, wire.path, strings.NewReader(legacyLookupQuestion("ls_users", selector)))
				r.Header.Set("X-Overlay-Want-Complete", "1")
				if wire.binary {
					r.Header.Set("x-aggregation", "yes")
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Equal(t, "true", w.Header().Get(gaspstatus.TopicSyncDoneHeader))
				check(t, selector, wire.name, w)
			})
		}
	}
}

func TestCompleteLookupReadOnlyIndexAcrossRestart(t *testing.T) {
	t.Cleanup(health.Default.Reset)
	dir := t.TempDir()
	outputPath, indexPath := filepath.Join(dir, "output"), filepath.Join(dir, "lookup")
	head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = head.Close() })
	overlaytest.SeedFundingBlock(t, head)
	tagged, op := completeStoredUMP(t)
	selectors := []string{
		fmt.Sprintf(`{"presentationHash":%q}`, completePresentation),
		fmt.Sprintf(`{"recoveryHash":%q}`, completeRecovery),
		fmt.Sprintf(`{"outpoint":%q}`, op.String()),
	}
	for _, phase := range []string{"failed admission", "restart"} {
		t.Run(phase, func(t *testing.T) {
			output, err := leveldb.OpenFile(outputPath, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = output.Close() })
			index, err := leveldb.OpenFile(indexPath, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = index.Close() })
			store := storage.New(output)
			eng, err := v3engine.New(&v3engine.Config{Storage: store, LookupDB: index, HeadersStore: head, BuiltinTopics: []string{topics.UMPTopicName}})
			require.NoError(t, err)
			if phase == "failed admission" {
				checkCompleteStoredRoutes(t, eng, selectors, "0", "false")
				require.NoError(t, index.SetReadOnly())
				_, _ = eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
			}
			topic, spent := topics.UMPTopicName, false
			out, err := store.FindOutput(t.Context(), op, &topic, &spent, true)
			require.NoError(t, err)
			require.NotNil(t, out.Beef)
			wantTotal := "0"
			if phase == "restart" {
				wantTotal = "1"
			}
			checkCompleteStoredRoutes(t, eng, selectors, wantTotal, "false")
			srv := NewServer(ServerConfig{})
			t.Cleanup(srv.Close)
			report := doctor.Collect(t.Context(), doctor.Inputs{LocalResults: srv.adminDoctorLocalResults(t.Context())})
			owed, err := store.HasOwed(topic, &op.Txid)
			require.NoError(t, err)
			require.Equal(t, phase == "failed admission", owed)
			for _, result := range report.Results {
				require.NotEqual(t, "overlay.lookup_index_incomplete", result.ID)
			}
		})
	}
}

func TestCompleteLookupStoredBEEFFailure(t *testing.T) {
	for _, fault := range []string{"subject", "ancillary", "missing ancillary"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = head.Close() })
			overlaytest.SeedFundingBlock(t, head)
			store := storage.New(db)
			eng, err := v3engine.New(&v3engine.Config{
				Storage: store, LookupDB: db, HeadersStore: head,
				IdentityLookup: bootTestIdentityLookup(t, store, db),
			})
			require.NoError(t, err)
			tagged, op := completeStoredUMP(t)
			_, err = eng.Submit(t.Context(), tagged, engine.SubmitModeHistorical, nil)
			require.NoError(t, err)
			selector := fmt.Sprintf(`{"presentationHash":%q}`, completePresentation)
			checkOutputs := func(phase string, want ...string) {
				t.Run(phase, func(t *testing.T) {
					runCompleteStoredRoutes(t, eng, []string{selector}, func(t *testing.T, _, wire string, w *httptest.ResponseRecorder) {
						require.Equal(t, "1", w.Header().Get("X-Overlay-Total"))
						require.Equal(t, "false", w.Header().Get("X-Overlay-Complete"))
						require.ElementsMatch(t, want, completeFallbackOutpoints(t, wire, w))
					})
				})
			}
			checkOutputs("healthy", op.String())
			subject, damaged := op.Txid.String(), op.Txid.String()
			if fault != "subject" {
				ancillary := chainhash.DoubleHashH([]byte("ancillary fixture"))
				require.NoError(t, db.Put([]byte("anci3:"+subject), ancillary[:], nil))
				damaged = ancillary.String()
			}
			if fault != "missing ancillary" {
				require.NoError(t, db.Put([]byte("beef3:"+damaged), []byte{0xff}, nil))
			}
			checkOutputs("damaged")
		})
	}
}
