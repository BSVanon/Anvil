package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func decisionTopics() map[string][]byte {
	return map[string][]byte{
		"tm_bound": declaredKnobJSON("tm_bound", "all_outputs", ""),
		"tm_other": declaredKnobJSON("tm_other", "all_outputs", ""),
	}
}

func overlayDecisionRegistry(t *testing.T, upstream string) (*sidecar.Registry, sidecar.Entry) {
	t.Helper()
	r := sidecar.New(t.TempDir(), nil)
	r.SetBindingCatalog(sidecar.BindingCatalog{
		AdmissionTopics: map[string]bool{"tm_bound": true},
		LookupServices:  map[string]bool{"ls_bound": true},
	})
	entry := sidecar.DefaultEntry("decision", upstream)
	entry.AdmissionTopics = []string{"tm_bound"}
	entry.LookupServices = []string{"ls_bound"}
	require.NoError(t, r.Add(entry))
	return r, entry
}

func submitDecision(h *v3engine.Handlers, beef []byte, topics string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Topics", topics)
	h.Submit(w, req)
	return w
}

func TestSidecarDecisionsKeepDeclaredIntersectionAndTopicLookup(t *testing.T) {
	body, tx := declaredKnobBEEF(t, 2)
	otherBody, otherTx := declaredKnobBEEF(t, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/anvil/admit":
			var request struct {
				Topic, Txid string
				Outputs     []uint32
				BEEF        []byte
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Topic != "tm_bound" ||
				request.Txid != tx.TxID().String() || !bytes.Equal(request.BEEF, body) {
				t.Errorf("unexpected admit request: %v", err)
			}
			if len(request.Outputs) != 2 || request.Outputs[0] != 0 || request.Outputs[1] != 1 {
				t.Errorf("admission candidates = %v, want [0 1]", request.Outputs)
			}
			_, _ = w.Write([]byte(`{"admit":[1,2,1]}`))
		case "/anvil/lookup":
			var request lookup.LookupQuestion
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Service != "ls_bound" || string(request.Query) != `{"custom":42}` {
				t.Errorf("unexpected lookup request: %+v %v", request, err)
			}
			_ = json.NewEncoder(w).Encode(map[string][]string{"outpoints": {
				tx.TxID().String() + ".0", tx.TxID().String() + ".1", tx.TxID().String() + ".2",
				otherTx.TxID().String() + ".0", tx.TxID().String() + ".999", "bad",
			}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	reg, entry := overlayDecisionRegistry(t, upstream.URL)

	var loadedBytes []byte
	var declDir string
	h, _, _, store := newDeclaredKnobEngineWithConfig(t, decisionTopics(), nil, false, func(c *v3engine.Config) {
		c.Sidecars, declDir = reg, c.DeclaredDir
		c.OnDeclaredLoad = func(loaded []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
			loadedBytes, _ = json.Marshal(loaded)
		}
	})
	original, err := os.ReadFile(filepath.Join(declDir, "tm_bound.json"))
	require.NoError(t, err)
	require.Equal(t, decisionTopics()["tm_bound"], original)

	resp := submitDecision(h, body, `["tm_bound"]`)
	require.Equalf(t, http.StatusOK, resp.Code, "%s", resp.Body.String())
	var steak map[string]struct{ OutputsToAdmit []uint32 }
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &steak))
	require.Equal(t, []uint32{1}, steak["tm_bound"].OutputsToAdmit)
	require.Equal(t, http.StatusOK, submitDecision(h, otherBody, `["tm_other"]`).Code)

	// Store refused output 2 in another topic as well. It must stay invisible
	// to the bound service, even though its transaction has a valid BEEF.
	beef, _, _, err := transaction.ParseBeef(body)
	require.NoError(t, err)
	require.NoError(t, store.InsertOutputs(t.Context(), "tm_other", tx.TxID(), []uint32{2}, nil, beef, nil))

	question := `{"service":"ls_bound","query":{"custom":42}}`
	w := httptest.NewRecorder()
	h.Lookup(w, httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(question)))
	require.Equalf(t, http.StatusOK, w.Code, "%s", w.Body.String())
	var answer lookup.LookupAnswer
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	require.Equal(t, lookup.AnswerTypeOutputList, answer.Type)
	require.Len(t, answer.Outputs, 1)
	require.Equal(t, uint32(1), answer.Outputs[0].OutputIndex)
	_, _, gotID, err := transaction.ParseBeef(answer.Outputs[0].Beef)
	require.NoError(t, err)
	require.Equal(t, tx.TxID(), gotID)

	require.NoError(t, reg.Remove(entry.Name))
	nowLoaded, refused := declared.LoadDir(declDir, v3engine.ReservedTopicNames())
	require.Empty(t, refused)
	nowBytes, err := json.Marshal(nowLoaded)
	require.NoError(t, err)
	require.Equal(t, loadedBytes, nowBytes)
	after, err := os.ReadFile(filepath.Join(declDir, "tm_bound.json"))
	require.NoError(t, err)
	require.Equal(t, original, after)

	require.NoError(t, reg.Add(entry))
	upstream.Close()
	w = httptest.NewRecorder()
	h.Lookup(w, httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(question)))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
}

func TestSidecarUnavailableSubmitKeepsStateAndAllowsConcurrentTopic(t *testing.T) {
	var behavior atomic.Int32
	slowEntered := make(chan struct{})
	lookupEntered := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch behavior.Load() {
		case 0:
			w.WriteHeader(http.StatusBadGateway)
		case 1:
			_, _ = w.Write([]byte(`{"admit":[null]}`))
		case 2:
			_, _ = io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/anvil/lookup" {
				close(lookupEntered)
			} else {
				close(slowEntered)
			}
			<-r.Context().Done()
		}
	}))
	defer upstream.Close()
	reg, _ := overlayDecisionRegistry(t, upstream.URL)
	h, _, _, store := newDeclaredKnobEngineWithConfig(t, decisionTopics(), nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
	h.Guard = routeguard.New(routeguard.MemoryBudget-routeguard.ExecAllowance, 1, 1, 500*time.Millisecond)
	var notifications atomic.Int32
	h.Engine.OnAdmission = func(*chainhash.Hash, *overlay.Steak, []byte) { notifications.Add(1) }
	withExec := func() ([]byte, *transaction.Transaction) {
		_, tx := declaredKnobBEEF(t, 1)
		lock := script.Script{script.Op1, script.OpDUP, script.OpCAT, script.OpDROP, script.OpTRUE}
		parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 50_000, LockingScript: &lock})
		tx.Inputs = nil
		tx.AddInputFromTx(parent, 0, nil)
		tx.Inputs[0].UnlockingScript = &script.Script{}
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		body, err := beef.AtomicBytes(tx.TxID())
		require.NoError(t, err)
		return body, tx
	}
	body, tx := withExec()
	assertUnavailable := func(resp *httptest.ResponseRecorder) {
		t.Helper()
		require.Equalf(t, http.StatusServiceUnavailable, resp.Code, "%s", resp.Body.String())
		require.Contains(t, resp.Body.String(), sidecar.FilterUnavailableCode)
		require.NotEmpty(t, resp.Header().Get("Retry-After"))
		for _, topic := range []string{"tm_bound", "tm_other"} {
			applied, err := store.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Txid: tx.TxID(), Topic: topic})
			require.NoError(t, err)
			require.False(t, applied)
			_, err = store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
			require.ErrorIs(t, err, engine.ErrNotFound)
		}
	}
	for _, mode := range []int32{0, 1} {
		behavior.Store(mode)
		assertUnavailable(submitDecision(h, body, `["tm_other","tm_bound"]`))
	}
	require.Zero(t, notifications.Load())

	behavior.Store(2)
	pending := make(chan *httptest.ResponseRecorder, 1)
	go func() { pending <- submitDecision(h, body, `["tm_other","tm_bound"]`) }()
	select {
	case <-slowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("filter was not called")
	}
	require.Positive(t, h.Guard.Reserved(), "the slow submit still holds its memory charge")
	doLookup := func(service string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.Lookup(w, httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(`{"service":"`+service+`","query":{}}`)))
		return w
	}
	slowLookup := make(chan *httptest.ResponseRecorder, 1)
	go func() { slowLookup <- doLookup("ls_bound") }()
	select {
	case <-lookupEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("bound lookup did not reach the sidecar")
	}
	healthyLookup := doLookup("ls_other")
	require.Equalf(t, http.StatusOK, healthyLookup.Code, "%s", healthyLookup.Body.String())

	otherBody, _ := withExec()
	other := make(chan *httptest.ResponseRecorder, 1)
	go func() { other <- submitDecision(h, otherBody, `["tm_other"]`) }()
	select {
	case response := <-other:
		require.Equalf(t, http.StatusOK, response.Code, "%s", response.Body.String())
	case <-time.After(2 * time.Second):
		t.Fatal("slow filter blocked a submit on another topic")
	}
	select {
	case response := <-pending:
		assertUnavailable(response)
	case <-time.After(5 * time.Second):
		t.Fatal("filter did not time out")
	}
	select {
	case response := <-slowLookup:
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("bound lookup did not time out")
	}
	upstream.Close()
	assertUnavailable(submitDecision(h, body, `["tm_other","tm_bound"]`))
	require.Zero(t, h.Guard.Reserved())
	require.Equal(t, int32(1), notifications.Load())
}

func TestSidecarGASPPausesOnlyBoundTopicAndResumes(t *testing.T) {
	var recovered atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !recovered.Load() {
			_, _ = io.Copy(io.Discard, r.Body)
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"admit":[0]}`))
	}))
	defer upstream.Close()
	reg, _ := overlayDecisionRegistry(t, upstream.URL)
	topics := decisionTopics()
	source, _, _, _ := newDeclaredKnobEngineWithConfig(t, topics, nil, false, nil)
	body, tx := declaredKnobBEEF(t, 1)
	_, err := v3engine.Submit(t.Context(), source.Engine, overlay.TaggedBEEF{
		Beef: body, Topics: []string{"tm_bound", "tm_other"},
	}, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)

	target, _, _, store := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
	target.Engine.SyncConfiguration = map[string]engine.SyncConfiguration{
		"tm_bound": {Peers: []string{standardSyncPeer}, Concurrency: 1},
		"tm_other": {Peers: []string{standardSyncPeer}, Concurrency: 1},
	}
	client := &gaspPeerClient{handler: canonicalGASPMux(source.Engine)}
	backoff := peerhygiene.NewSyncBackoff(25*time.Millisecond, time.Second)
	run := func() (*gaspRunStats, error) {
		stats := &gaspRunStats{}
		err := syncStandardPeersRun(t.Context(), target.Engine, client, slog.Default(), nil, backoff, stats)
		return stats, err
	}
	held := func(topic string) bool {
		t.Helper()
		_, err := store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
		require.True(t, err == nil || errors.Is(err, engine.ErrNotFound), "%v", err)
		return err == nil
	}
	otherStored := make(chan struct{}, 1)
	store.SetSidecarEvents(func(topic string, _ fmt.Stringer, _ []uint32) {
		if topic == "tm_other" {
			otherStored <- struct{}{}
		}
	})
	type result struct {
		stats *gaspRunStats
		err   error
	}
	finished := make(chan result, 1)
	go func() {
		stats, err := run()
		finished <- result{stats, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("GASP did not call the filter")
	}
	select {
	case <-otherStored:
	case <-time.After(2 * time.Second):
		t.Fatal("bound filter held up the other topic's GASP admission")
	}
	close(release)
	initial := <-finished
	require.NoError(t, initial.err)
	require.Positive(t, initial.stats.failed)
	require.True(t, held("tm_other"))
	require.False(t, held("tm_bound"))
	recovered.Store(true)
	require.True(t, reg.AdmissionPaused("tm_bound"))
	paused, err := run()
	require.NoError(t, err)
	require.Positive(t, paused.backingOff)
	require.False(t, held("tm_bound"))
	<-time.After(3100 * time.Millisecond)
	_, err = run()
	require.NoError(t, err)
	require.True(t, held("tm_bound"))
}

func TestSidecarRefusalPrecedesNetworkAcceptanceBroadcast(t *testing.T) {
	var ready atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var decision struct{ Topic string }
		if err := json.NewDecoder(r.Body).Decode(&decision); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if decision.Topic == "tm_bound" && !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"admit":[0]}`))
	}))
	defer upstream.Close()
	reg := sidecar.New(t.TempDir(), nil)
	reg.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_first": true, "tm_bound": true}})
	entry := sidecar.DefaultEntry("decision", upstream.URL)
	entry.AdmissionTopics = []string{"tm_first", "tm_bound"}
	require.NoError(t, reg.Add(entry))
	body, tx := declaredKnobBEEF(t, 1)

	arc := &declaredKnobARC{}
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	network := httptest.NewServer(arc)
	defer network.Close()
	topics := map[string][]byte{
		"tm_first": declaredKnobJSON("tm_first", "all_outputs", "network_accepted"),
		"tm_other": declaredKnobJSON("tm_other", "all_outputs", "network_accepted"),
		"tm_bound": declaredKnobJSON("tm_bound", "all_outputs", ""),
	}
	h, _, _, _ := newDeclaredKnobEngineWithConfig(t, topics, txrelay.NewARCClient(network.URL, ""), false, func(c *v3engine.Config) { c.Sidecars = reg })

	const requested = `["tm_other","tm_first","tm_bound"]`
	failed := submitDecision(h, body, requested)
	require.Equalf(t, http.StatusServiceUnavailable, failed.Code, "%s", failed.Body.String())
	require.Contains(t, failed.Body.String(), sidecar.FilterUnavailableCode)
	posts, _, _ := arc.calls()
	require.Zero(t, posts, "a network acceptance check propagated the rejected submit")

	ready.Store(true)
	accepted := submitDecision(h, body, requested)
	require.Equalf(t, http.StatusOK, accepted.Code, "%s", accepted.Body.String())
	posts, _, _ = arc.calls()
	require.Equal(t, 1, posts, "the original shared acceptance check still applies")
}
