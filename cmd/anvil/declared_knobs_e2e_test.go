package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

type declaredKnobARC struct {
	mu              sync.Mutex
	txid, post, get string
	posts, gets     int
	bodies          [][]byte
	missingFirst    bool
}

var declaredKnobLockTime atomic.Uint32

func (a *declaredKnobARC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method == http.MethodPost {
		a.posts++
		body, _ := io.ReadAll(r.Body)
		a.bodies = append(a.bodies, body)
		if a.missingFirst && a.posts == 1 {
			w.WriteHeader(462)
			_, _ = w.Write([]byte(`{"detail":"missing inputs"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: a.txid, Status: a.post})
		return
	}
	a.gets++
	_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: a.txid, Status: a.get})
}

func (a *declaredKnobARC) reset(txid, post, get string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.txid, a.post, a.get, a.posts, a.gets, a.missingFirst, a.bodies = txid, post, get, 0, 0, false, nil
}

func (a *declaredKnobARC) calls() (int, int, [][]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.posts, a.gets, append([][]byte(nil), a.bodies...)
}

func declaredKnobJSON(topic, scan, admit string) []byte {
	admission := `"scan":"` + scan + `",`
	if admit != "" {
		admission += `"admit_on":"` + admit + `",`
	}
	return []byte(`{"anvil_topic":1,"member_match":"exact","manager":"` + topic + `","service":"ls_` + strings.TrimPrefix(topic, "tm_") + `","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{` + admission + `"rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`)
}

func newDeclaredKnobEngine(t *testing.T, topics map[string][2]string, arcURL string) (*v3engine.Handlers, *legacyshim.Shim, *headers.Store, *anvilstorage.Storage) {
	t.Helper()
	var arc *txrelay.ARCClient
	if arcURL != "" {
		arc = txrelay.NewARCClient(arcURL, "")
	}
	return newDeclaredKnobEngineWithOptions(t, topics, arc, false)
}

func newDeclaredKnobEngineWithOptions(t *testing.T, topics map[string][2]string, arc *txrelay.ARCClient, withBroadcaster bool) (*v3engine.Handlers, *legacyshim.Shim, *headers.Store, *anvilstorage.Storage) {
	t.Helper()
	bodies := make(map[string][]byte, len(topics))
	for name, knob := range topics {
		bodies[name] = declaredKnobJSON(name, knob[0], knob[1])
	}
	return newDeclaredKnobEngineFromJSON(t, bodies, arc, withBroadcaster)
}

func newDeclaredKnobEngineFromJSON(t *testing.T, topics map[string][]byte, arc *txrelay.ARCClient, withBroadcaster bool) (*v3engine.Handlers, *legacyshim.Shim, *headers.Store, *anvilstorage.Storage) {
	t.Helper()
	return newDeclaredKnobEngineWithConfig(t, topics, arc, withBroadcaster, nil)
}

func newDeclaredKnobEngineWithConfig(t *testing.T, topics map[string][]byte, arc *txrelay.ARCClient, withBroadcaster bool, configure func(*v3engine.Config), mempools ...*txrelay.Mempool) (*v3engine.Handlers, *legacyshim.Shim, *headers.Store, *anvilstorage.Storage) {
	t.Helper()
	root := t.TempDir()
	open := func(name string) *leveldb.DB {
		db, err := leveldb.OpenFile(filepath.Join(root, name), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	storageDB, lookupDB := open("storage"), open("lookup")
	dir := filepath.Join(root, "topics")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range topics {
		if _, err := declared.Parse(body); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), body, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	headersStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headersStore.Close() })
	overlaytest.SeedFundingBlock(t, headersStore)
	var network declaredadmission.NetworkCheck
	var broadcaster transaction.Broadcaster
	if arc != nil {
		var mempool *txrelay.Mempool
		if len(mempools) != 0 {
			mempool = mempools[0]
		} else {
			mempool = txrelay.NewMempool()
		}
		b := txrelay.NewBroadcaster(mempool, arc, slog.Default())
		network = b.NetworkAdmissionCheck(headersStore)
		if withBroadcaster {
			broadcaster = txrelay.NewSDKBroadcaster(b)
		}
	}
	store := anvilstorage.New(storageDB)
	cfg := &v3engine.Config{Storage: store, HeadersStore: headersStore, LookupDB: lookupDB, HostingURL: "https://anvil.test", DeclaredDir: dir, NetworkCheck: network, Broadcaster: broadcaster}
	if configure != nil {
		configure(cfg)
	}
	eng, err := v3engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v3engine.NewHandlers(eng), &legacyshim.Shim{Engine: eng}, headersStore, store
}

func declaredKnobServer(t *testing.T, topics map[string][2]string, arcURL string) string {
	t.Helper()
	h, shim, _, _ := newDeclaredKnobEngine(t, topics, arcURL)
	mux := http.NewServeMux()
	h.Register(mux, nil)
	shim.Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func declaredKnobServerHeaders(t *testing.T, topics map[string][2]string, arcURL string) (string, *headers.Store) {
	t.Helper()
	h, shim, store, _ := newDeclaredKnobEngine(t, topics, arcURL)
	mux := http.NewServeMux()
	h.Register(mux, nil)
	shim.Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, store
}

func declaredKnobBEEF(t *testing.T, matches int) ([]byte, *transaction.Transaction) {
	t.Helper()
	matching, other := script.Script{script.OpTRUE}, script.Script{script.OpFALSE}
	outputs := make([]*transaction.TransactionOutput, 0, matches+1)
	for range matches {
		outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &matching})
	}
	outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &other})
	tx := overlaytest.SpendingTx(t, outputs...)
	tx.LockTime = declaredKnobLockTime.Add(1)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return body, tx
}

func postDeclaredKnob(t *testing.T, base, path string, body []byte, topics []string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	encoded, _ := json.Marshal(topics)
	req.Header.Set("X-Topics", string(encoded))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func requireKnobRefusal(t *testing.T, code int, raw []byte, want string) {
	t.Helper()
	var got struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || code != http.StatusUnprocessableEntity || got.Code != want {
		t.Fatalf("response=%d %s, want 422 %s", code, raw, want)
	}
}

func TestDeclaredKnobsRealRoutesSingleMatchAndOneWalk(t *testing.T) {
	arc := &declaredKnobARC{}
	arcServer := httptest.NewServer(arc)
	defer arcServer.Close()
	base := declaredKnobServer(t, map[string][2]string{"tm_single": {"single_match", ""}, "tm_one": {"all_outputs", "network_accepted"}, "tm_two": {"all_outputs", "network_accepted"}}, arcServer.URL)
	two, tx := declaredKnobBEEF(t, 2)
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	canonical, _, canonicalBody := postDeclaredKnob(t, base, "/submit", two, []string{"tm_single"})
	legacy, _, legacyBody := postDeclaredKnob(t, base, "/overlay/submit", two, []string{"tm_single"})
	requireKnobRefusal(t, canonical, canonicalBody, "topic_multiple_matches")
	requireKnobRefusal(t, legacy, legacyBody, "topic_multiple_matches")
	if !bytes.Equal(canonicalBody, legacyBody) {
		t.Fatalf("route refusal bodies differ: %s / %s", canonicalBody, legacyBody)
	}
	one, oneTx := declaredKnobBEEF(t, 1)
	arc.reset(oneTx.TxID().String(), "SEEN_ON_NETWORK", "")
	if code, _, body := postDeclaredKnob(t, base, "/submit", one, []string{"tm_single"}); code != http.StatusOK {
		t.Fatalf("single matching output=%d %s", code, body)
	}
	arc.reset(oneTx.TxID().String(), "SEEN_ON_NETWORK", "")
	if code, _, body := postDeclaredKnob(t, base, "/submit", one, []string{"tm_one", "tm_two"}); code != http.StatusOK {
		t.Fatalf("two network topics=%d %s", code, body)
	}
	if posts, _, _ := arc.calls(); posts != 1 {
		t.Fatalf("ARC POSTs=%d, want one broadcaster walk", posts)
	}
	none, noneTx := declaredKnobBEEF(t, 0)
	arc.reset(noneTx.TxID().String(), "SEEN_ON_NETWORK", "")
	if code, _, body := postDeclaredKnob(t, base, "/submit", none, []string{"tm_one", "tm_two"}); code != http.StatusOK {
		t.Fatalf("non-match=%d %s", code, body)
	}
	if posts, gets, _ := arc.calls(); posts != 0 || gets != 0 {
		t.Fatalf("non-match ARC calls POST=%d GET=%d, want zero", posts, gets)
	}
}

func TestDeclaredKnobsRealRouteNetworkVerdictsAndRetry(t *testing.T) {
	arc := &declaredKnobARC{}
	arcServer := httptest.NewServer(arc)
	defer arcServer.Close()
	base := declaredKnobServer(t, map[string][2]string{"tm_net": {"all_outputs", "network_accepted"}, "tm_local": {"all_outputs", ""}}, arcServer.URL)
	for _, test := range []struct {
		name, post, get, want string
		status                int
	}{
		{"seen", "SEEN_ON_NETWORK", "", "", http.StatusOK},
		{"rejected", "REJECTED", "", "network_rejected", http.StatusUnprocessableEntity},
		{"double-spend", "DOUBLE_SPEND_ATTEMPTED", "STORED", "network_double_spend", http.StatusUnprocessableEntity},
		{"stored", "STORED", "", "network_unconfirmed", http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, tx := declaredKnobBEEF(t, 1)
			arc.reset(tx.TxID().String(), test.post, test.get)
			status, hdr, raw := postDeclaredKnob(t, base, "/submit", body, []string{"tm_net"})
			if status != test.status {
				t.Fatalf("status=%d body=%s", status, raw)
			}
			if test.want != "" {
				var got struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(raw, &got)
				if got.Code != test.want {
					t.Fatalf("code=%q body=%s", got.Code, raw)
				}
			}
			if test.want == "network_unconfirmed" && hdr.Get("Retry-After") != "5" {
				t.Fatalf("Retry-After=%q", hdr.Get("Retry-After"))
			}
		})
	}
	body, tx := declaredKnobBEEF(t, 1)
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	arc.mu.Lock()
	arc.missingFirst = true
	arc.mu.Unlock()
	if code, _, raw := postDeclaredKnob(t, base, "/submit", body, []string{"tm_net"}); code != http.StatusOK {
		t.Fatalf("orphan fallback=%d %s", code, raw)
	}
	posts, _, bodies := arc.calls()
	if posts != 2 || len(bodies) != 2 || len(bodies[1]) < 4 || !bytes.Equal(bodies[1][:4], []byte{2, 0, 0xbe, 0xef}) {
		t.Fatalf("orphan fallback posts=%d second=%x, want BEEF V2", posts, bodies[1][:min(4, len(bodies[1]))])
	}
	// A topic without admit_on retains local-mempool behavior despite ARC's refusal.
	local, localTx := declaredKnobBEEF(t, 1)
	arc.reset(localTx.TxID().String(), "DOUBLE_SPEND_ATTEMPTED", "STORED")
	if code, _, raw := postDeclaredKnob(t, base, "/submit", local, []string{"tm_local"}); code != http.StatusOK {
		t.Fatalf("local admission=%d %s", code, raw)
	}
}

func TestDeclaredKnobsRealRouteDoesNotRememberRefusals(t *testing.T) {
	arc := &declaredKnobARC{}
	arcServer := httptest.NewServer(arc)
	defer arcServer.Close()
	base, headersStore := declaredKnobServerHeaders(t, map[string][2]string{"tm_net": {"all_outputs", "network_accepted"}}, arcServer.URL)
	body, tx := declaredKnobBEEF(t, 1)
	arc.reset(tx.TxID().String(), "DOUBLE_SPEND_ATTEMPTED", "STORED")
	if code, _, raw := postDeclaredKnob(t, base, "/submit", body, []string{"tm_net"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("double-spend=%d %s", code, raw)
	}
	previous, err := headersStore.HashAtHeight(overlaytest.FundingHeight)
	if err != nil {
		t.Fatal(err)
	}
	root := p2pchainhash.Hash(*tx.TxID())
	mined := true
	tx.MerklePath = transaction.NewMerklePath(overlaytest.FundingHeight+1, [][]*transaction.PathElement{{{Offset: 0, Hash: tx.TxID(), Txid: &mined}}})
	if err := headersStore.AddHeaders(overlaytest.FundingHeight+1, []*wire.BlockHeader{wire.NewBlockHeader(1, previous, &root, 0x1d00ffff, 0)}); err != nil {
		t.Fatal(err)
	}
	proof, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	proofBody, err := proof.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	arc.reset(tx.TxID().String(), "REJECTED", "")
	if code, _, raw := postDeclaredKnob(t, base, "/submit", proofBody, []string{"tm_net"}); code != http.StatusOK {
		t.Fatalf("proven retry=%d %s", code, raw)
	}
	if posts, gets, _ := arc.calls(); posts != 0 || gets != 0 {
		t.Fatalf("proven retry ARC calls POST=%d GET=%d, want zero", posts, gets)
	}
	other, otherTx := declaredKnobBEEF(t, 1)
	arc.reset(otherTx.TxID().String(), "REJECTED", "")
	if code, _, raw := postDeclaredKnob(t, base, "/submit", other, []string{"tm_net"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("rejected=%d %s", code, raw)
	}
	arc.reset(otherTx.TxID().String(), "SEEN_ON_NETWORK", "")
	if code, _, raw := postDeclaredKnob(t, base, "/submit", other, []string{"tm_net"}); code != http.StatusOK {
		t.Fatalf("fresh verdict retry=%d %s", code, raw)
	}
}
