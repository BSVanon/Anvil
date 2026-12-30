package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func neutralCompleteDeclaration(t *testing.T, order string) []byte {
	t.Helper()
	raw, err := os.ReadFile("../overlay/declared/testdata/valid/tm_test_tagged.json")
	require.NoError(t, err)
	var declaration map[string]any
	require.NoError(t, json.Unmarshal(raw, &declaration))
	lookup := declaration["lookup"].(map[string]any)
	lookup["order"].(map[string]any)["mode"] = order
	lookup["paging"] = map[string]any{"limit_field": "limit", "offset_field": "offset", "default": 1, "max": 10}
	raw, err = json.Marshal(declaration)
	require.NoError(t, err)
	return raw
}

func neutralCompleteOutputs() []*transaction.TransactionOutput {
	lock := script.Script{script.OpTRUE}
	tag := append(script.Script{script.OpFALSE, script.OpRETURN, 8}, []byte("test_tag")...)
	return []*transaction.TransactionOutput{{LockingScript: &lock, Satoshis: 1}, {LockingScript: &tag}}
}

func TestCompleteDeclaredAdmissionFailureRestart(t *testing.T) {
	raw := neutralCompleteDeclaration(t, "admitted_asc")
	question := legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`)
	for _, fault := range []string{"index write", "all notification writes", "legacy unmarked gap"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			var storedID string
			t.Run("before restart", func(t *testing.T) {
				var opener []func(string) (*leveldb.DB, error)
				var writeFault *declaredIndexWriteFault
				if fault == "index write" {
					opener = append(opener, func(path string) (*leveldb.DB, error) {
						fs, err := levelstorage.OpenFile(path, false)
						if err != nil {
							return nil, err
						}
						t.Cleanup(func() { require.NoError(t, fs.Close()) })
						writeFault = &declaredIndexWriteFault{Storage: fs}
						return leveldb.Open(writeFault, nil)
					})
				}
				f := declaredCompleteSetup(t, dir, goldenDeclaredTopic, goldenDeclaredService, raw, opener...)
				overlaytest.SeedFundingBlock(t, f.head)
				tx := overlaytest.SpendingTx(t, neutralCompleteOutputs()...)
				storedID = tx.TxID().String()
				if fault == "legacy unmarked gap" {
					// v3.10.3's on-disk shape after an uncovered output:
					// a v1 completion marker, stored membership, no row or intent.
					f.insert(t, goldenDeclaredTopic, goldenDeclaredService, tx, false)
					require.NoError(t, f.index.Put(declaredlookup.CompletionMarkerKey(f.namespace), []byte{1}, nil))
				} else {
					f.check(t, question, "true", "0", nil)
					beef, err := tx.BEEF()
					require.NoError(t, err)
					called := false
					_, err = v3engine.Submit(t.Context(), f.eng, overlay.TaggedBEEF{
						Beef: beef, Topics: []string{goldenDeclaredTopic},
					}, engine.SubmitModeHistorical, func(*overlay.Steak) {
						called = true
						if fault == "all notification writes" {
							require.NoError(t, f.index.SetReadOnly())
						} else {
							writeFault.fail.Store(true)
						}
					})
					require.True(t, called)
					require.Error(t, err)
					if writeFault != nil {
						require.True(t, writeFault.hit.Load())
					}
					dirty, err := f.index.Has([]byte(f.namespace+"\x00d"), nil)
					require.NoError(t, err)
					require.False(t, dirty)
					pending := f.index.NewIterator(util.BytesPrefix([]byte(f.namespace+"\x00n:")), nil)
					hasPending, pendingErr := pending.First(), pending.Error()
					pending.Release()
					require.NoError(t, pendingErr)
					require.True(t, hasPending)
				}
				topic := goldenDeclaredTopic
				stored, err := f.store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID()}, &topic, nil, true)
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.NotNil(t, stored.Beef)
				f.check(t, question, "false", "0", nil)
			})
			t.Run("after restart", func(t *testing.T) {
				f := declaredCompleteSetup(t, dir, goldenDeclaredTopic, goldenDeclaredService, raw)
				f.check(t, question, "true", "1", func(wire string, body []byte) {
					require.Equal(t, []string{storedID}, declaredAnswerIDs(t, wire, body))
				})
			})
		})
	}
}

// A failed journal write leaves the pending transition durable and the
// index row absent. Restart opens the same database without the fault.
type declaredIndexWriteFault struct {
	levelstorage.Storage
	fail, hit atomic.Bool
}

func (f *declaredIndexWriteFault) Create(fd levelstorage.FileDesc) (levelstorage.Writer, error) {
	writer, err := f.Storage.Create(fd)
	if err != nil || fd.Type != levelstorage.TypeJournal {
		return writer, err
	}
	return declaredIndexFaultWriter{Writer: writer, fault: f}, nil
}

type declaredIndexFaultWriter struct {
	levelstorage.Writer
	fault *declaredIndexWriteFault
}

func (w declaredIndexFaultWriter) Write(p []byte) (int, error) {
	if w.fault.fail.CompareAndSwap(true, false) {
		w.fault.hit.Store(true)
		return 0, errors.New("declared index journal write failed")
	}
	return w.Writer.Write(p)
}

type declaredBudgetStorage struct {
	engine.Storage
	attempts int
}

func (s *declaredBudgetStorage) FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic *string, spent *bool, beef bool) (*engine.Output, error) {
	s.attempts++
	return s.Storage.FindOutput(ctx, outpoint, topic, spent, beef)
}

func TestCompleteDeclaredCandidateAndWireBounds(t *testing.T) {
	raw := neutralCompleteDeclaration(t, "primary_key")
	f := declaredCompleteSetup(t, t.TempDir(), goldenDeclaredTopic, goldenDeclaredService, raw)
	tx := transaction.NewTransaction()
	for _, output := range neutralCompleteOutputs() {
		tx.AddOutput(output)
	}
	f.insert(t, goldenDeclaredTopic, goldenDeclaredService, tx, true)
	store := &declaredBudgetStorage{Storage: f.eng.Storage}
	f.eng.Storage = store
	const distinctive = "distinctive-candidates-value"
	question := legacyLookupQuestion(goldenDeclaredService, `{"list":"`+distinctive+`"}`)
	last := 1
	for _, n := range []int{10001, 30000, 100001} {
		batch := new(leveldb.Batch)
		for i := last; i < n; i++ {
			key := fmt.Sprintf("%s\x00p:ffff%060x:0", f.namespace, i)
			batch.Put([]byte(key), []byte(`{"captures":[],"indexes":[]}`))
		}
		require.NoError(t, f.index.Write(batch, nil))
		last = n
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			store.attempts = 0
			if n <= 100000 {
				f.check(t, question, "false", fmt.Sprint(n), func(wire string, body []byte) {
					require.LessOrEqual(t, len(body), 2<<20)
					require.Equal(t, []string{tx.TxID().String()}, declaredAnswerIDs(t, wire, body))
				})
				require.Equal(t, 3*10000, store.attempts)
				return
			}
			checkDeclaredRefusal(t, f, question, distinctive, 503, "candidates_over_limit", "query exceeds the candidate limit")
			require.Zero(t, store.attempts)
		})
	}
}

func checkDeclaredRefusal(t *testing.T, f declaredCompleteFixture, question, secret string, status int, code, message string) {
	t.Helper()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	for _, wire := range declaredWires {
		w := completeRoutePost(f.srv, wire.path, question, declaredCompleteHeaders)
		require.Equal(t, status, w.Code)
		var result struct{ Code, Error, Message string }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, code, result.Code)
		require.Equal(t, message, result.Message+result.Error)
		require.Empty(t, w.Header().Get("X-Overlay-Complete"))
		require.Empty(t, w.Header().Get("X-Overlay-Total"))
		require.False(t, strings.Contains(w.Body.String()+fmt.Sprint(w.Header())+logs.String(), secret))
	}
}

func TestCompleteDeclaredSidecarLegacyAndLateShimFailure(t *testing.T) {
	f := declaredCompleteSetup(t, t.TempDir(), goldenDeclaredTopic, goldenDeclaredService, neutralCompleteDeclaration(t, "primary_key"))
	query := legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`)
	tx := transaction.NewTransaction()
	for _, output := range neutralCompleteOutputs() {
		tx.AddOutput(output)
	}
	f.insert(t, goldenDeclaredTopic, goldenDeclaredService, tx, true)
	f.check(t, query, "true", "1", nil)

	const secret = "private-metadata-value"
	f.shim.Metadata = map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){
		goldenDeclaredService: func(*transaction.Outpoint) (json.RawMessage, bool, error) {
			return json.RawMessage(secret), true, nil
		},
	}
	w := completeRoutePost(f.srv, "/overlay/query", query, declaredCompleteHeaders)
	require.Equal(t, 500, w.Code)
	require.Empty(t, w.Header().Get("X-Overlay-Complete"))
	require.Empty(t, w.Header().Get("X-Overlay-Total"))
	require.False(t, strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), secret))
	f.shim.Metadata = nil

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"outpoints":[%q]}`, tx.TxID().String()+".0")
	}))
	t.Cleanup(server.Close)
	entry := sidecar.DefaultEntry("lookup", server.URL)
	entry.LookupServices = []string{goldenDeclaredService}
	require.NoError(t, f.reg.Add(entry))
	for _, wire := range declaredWires {
		t.Run(wire.name, func(t *testing.T) {
			h := map[string][]string{}
			if wire.binary {
				h["x-aggregation"] = []string{"yes"}
			}
			legacy := completeRoutePost(f.srv, wire.path, query, h)
			h["X-Overlay-Want-Complete"] = []string{"1"}
			complete := completeRoutePost(f.srv, wire.path, query, h)
			require.Equal(t, 200, legacy.Code)
			require.Equal(t, legacy.Code, complete.Code)
			require.Equal(t, legacy.Body.Bytes(), complete.Body.Bytes())
			require.Equal(t, "false", complete.Header().Get("X-Overlay-Complete"))
			require.Empty(t, complete.Header().Get("X-Overlay-Total"))
			require.Equal(t, "true", complete.Header().Get(gaspstatus.TopicSyncDoneHeader))
		})
	}
}

func TestCompleteDeclaredWireByteBudget(t *testing.T) {
	f := declaredCompleteSetup(t, t.TempDir(), goldenDeclaredTopic, goldenDeclaredService, neutralCompleteDeclaration(t, "primary_key"))
	small := transaction.NewTransaction()
	large := transaction.NewTransaction()
	outputs := neutralCompleteOutputs()
	for _, output := range outputs {
		small.AddOutput(output)
	}
	largeScript := script.Script(bytes.Repeat([]byte{script.OpTRUE}, (2<<20)+1))
	large.AddOutput(&transaction.TransactionOutput{LockingScript: &largeScript, Satoshis: 1})
	large.AddOutput(outputs[1])
	f.insert(t, goldenDeclaredTopic, goldenDeclaredService, small, true)
	f.insert(t, goldenDeclaredTopic, goldenDeclaredService, large, true)
	f.check(t, legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`), "false", "2", func(wire string, body []byte) {
		require.LessOrEqual(t, len(body), 2<<20)
		require.Equal(t, []string{small.TxID().String()}, declaredAnswerIDs(t, wire, body))
	})
}

func TestCompleteDeclaredCorruptRowRefusal(t *testing.T) {
	f := declaredCompleteSetup(t, t.TempDir(), goldenDeclaredTopic, goldenDeclaredService, neutralCompleteDeclaration(t, "primary_key"))
	const secret = "distinctive-decode-value"
	key := fmt.Sprintf("%s\x00p:%064x:0", f.namespace, 1)
	require.NoError(t, f.index.Put([]byte(key), []byte(secret), nil))
	query := legacyLookupQuestion(goldenDeclaredService, `{"list":"`+secret+`"}`)
	checkDeclaredRefusal(t, f, query, secret, 503, "lookup_incomplete", "lookup could not enumerate all matches")
}
