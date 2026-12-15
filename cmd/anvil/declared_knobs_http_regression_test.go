package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

type heldDeclaredKnobARC struct {
	txid    string
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	posts   atomic.Int32
}

func (a *heldDeclaredKnobARC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		return
	}
	a.posts.Add(1)
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-a.release
	_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: a.txid, Status: "DOUBLE_SPEND_ATTEMPTED"})
	select {
	case a.done <- struct{}{}:
	default:
	}
}

func hasDeclaredKnobTopicOutput(t *testing.T, store *anvilstorage.Storage, tx *transaction.Transaction, topic string) bool {
	t.Helper()
	output, err := store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
	return err == nil && output != nil
}

func TestDeclaredKnobsLegacyAdmissionUsesRealAsyncBroadcaster(t *testing.T) {
	body, tx := declaredKnobBEEF(t, 1)
	arc := &heldDeclaredKnobARC{
		txid: tx.TxID().String(), started: make(chan struct{}, 1),
		release: make(chan struct{}), done: make(chan struct{}, 1),
	}
	arcServer := httptest.NewServer(arc)
	defer arcServer.Close()
	var releaseOnce sync.Once
	releaseARC := func() { releaseOnce.Do(func() { close(arc.release) }) }
	defer releaseARC()

	topic := "tm_legacy_admission"
	legacyJSON := declaredKnobJSON(topic, "all_outputs", "")
	arcClient := txrelay.NewARCClient(arcServer.URL, "")
	handlers, _, _, store := newDeclaredKnobEngineFromJSON(t, map[string][]byte{topic: legacyJSON}, arcClient, true)
	mux := http.NewServeMux()
	handlers.Register(mux, nil)
	server := httptest.NewServer(mux)
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL+"/submit", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Topics", `["`+topic+`"]`)
	type result struct {
		status int
		body   []byte
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		resp, requestErr := http.DefaultClient.Do(req)
		if requestErr != nil {
			resultCh <- result{err: requestErr}
			return
		}
		defer resp.Body.Close()
		raw, requestErr := io.ReadAll(resp.Body)
		resultCh <- result{status: resp.StatusCode, body: raw, err: requestErr}
	}()

	select {
	case got := <-resultCh:
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("legacy submit status=%d body=%s err=%v", got.status, got.body, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("legacy submit waited for ARC instead of local-mempool admission")
	}
	select {
	case <-arc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("asynchronous ARC walk was not queued")
	}
	if !hasDeclaredKnobTopicOutput(t, store, tx, topic) {
		t.Fatal("local-mempool acceptance did not admit the legacy topic output")
	}
	releaseARC()
	select {
	case <-arc.done:
	case <-time.After(2 * time.Second):
		t.Fatal("ARC did not answer the queued walk")
	}
	if arc.posts.Load() != 1 || !hasDeclaredKnobTopicOutput(t, store, tx, topic) {
		t.Fatalf("ARC posts=%d admitted=%v, want one refused walk with admission retained", arc.posts.Load(), hasDeclaredKnobTopicOutput(t, store, tx, topic))
	}
}

func declaredKnobCapOutputs(padding int) []*transaction.TransactionOutput {
	match := script.Script{script.OpTRUE}
	outputs := []*transaction.TransactionOutput{{LockingScript: &match, Satoshis: 1}}
	if padding > 0 {
		pad := script.Script(append([]byte{script.OpFALSE, script.OpRETURN}, make([]byte, padding)...))
		outputs = append(outputs, &transaction.TransactionOutput{LockingScript: &pad})
	}
	return outputs
}

func declaredKnobAtomicBEEF(t *testing.T, tx *transaction.Transaction) ([]byte, *transaction.Beef) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, _, err := transaction.ParseBeef(raw)
	if err != nil {
		t.Fatal(err)
	}
	return raw, parsed
}

func declaredKnobStoredSize(t *testing.T, beef *transaction.Beef) uint64 {
	t.Helper()
	raw, err := anvilstorage.StorableBEEFBytes(beef, nil)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(len(raw))
}

func TestDeclaredKnobsSubmitRejectsMergedAncestorOverMultiTopicCap(t *testing.T) {
	parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: knobScript(script.Script{script.OpTRUE}), Satoshis: 2,
	})
	offer := transaction.NewTransaction()
	offer.AddInputFromTx(parent, 0, nil)
	offer.Inputs[0].UnlockingScript = &script.Script{}
	for _, output := range declaredKnobCapOutputs(0) {
		offer.AddOutput(output)
	}
	storedOffer, err := transaction.NewBeefFromTransaction(offer)
	if err != nil {
		t.Fatal(err)
	}
	provenOffer := offer.Clone()
	mined := true
	provenOffer.MerklePath = transaction.NewMerklePath(overlaytest.FundingHeight+1, [][]*transaction.PathElement{
		{{Offset: 0, Hash: provenOffer.TxID(), Txid: &mined}},
	})
	spend := transaction.NewTransaction()
	spend.AddInputFromTx(provenOffer, 0, nil)
	spend.Inputs[0].UnlockingScript = &script.Script{}
	for _, output := range declaredKnobCapOutputs(1400) {
		spend.AddOutput(output)
	}
	spendRaw, _ := declaredKnobAtomicBEEF(t, spend)
	normalized, err := beefnorm.Parse(spendRaw)
	if err != nil {
		t.Fatal(err)
	}
	base := normalized.Beef
	maximum := declaredKnobStoredSize(t, base)
	final := base.Clone()
	if err := final.MergeBeef(storedOffer); err != nil {
		t.Fatal(err)
	}
	if got := declaredKnobStoredSize(t, final); got <= maximum {
		t.Fatalf("merged fixture size=%d, want over cap %d", got, maximum)
	}

	topicA, topicB := "tm_http_cap_a", "tm_http_cap_b"
	jsonA := bytes.Replace(declaredKnobJSON(topicA, "all_outputs", ""), []byte(`"scan":"all_outputs",`), []byte(fmt.Sprintf(`"scan":"all_outputs","max_tx_beef_bytes":%d,`, maximum)), 1)
	handlers, _, headersStore, store := newDeclaredKnobEngineFromJSON(t, map[string][]byte{
		topicA: jsonA,
		topicB: declaredKnobJSON(topicB, "all_outputs", ""),
	}, nil, false)
	previous, err := headersStore.HashAtHeight(overlaytest.FundingHeight)
	if err != nil {
		t.Fatal(err)
	}
	root := p2pchainhash.Hash(*provenOffer.TxID())
	if err := headersStore.AddHeaders(overlaytest.FundingHeight+1, []*wire.BlockHeader{
		wire.NewBlockHeader(1, previous, &root, 0x1d00ffff, 0),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(t.Context(), topicB, offer.TxID(), []uint32{0}, nil, storedOffer, nil); err != nil {
		t.Fatalf("seed B output: %v", err)
	}
	mux := http.NewServeMux()
	handlers.Register(mux, nil)
	server := httptest.NewServer(mux)
	defer server.Close()

	status, _, response := postDeclaredKnob(t, server.URL, "/submit", spendRaw, []string{topicA, topicB})
	requireKnobRefusal(t, status, response, "topic_tx_beef_too_large")
	for _, topic := range []string{topicA, topicB} {
		outpoint := &transaction.Outpoint{Txid: *spend.TxID(), Index: 0}
		output, findErr := store.FindOutput(t.Context(), outpoint, &topic, nil, false)
		if !errors.Is(findErr, engine.ErrNotFound) {
			t.Errorf("new output stored for %s: output=%+v err=%v", topic, output, findErr)
		}
		applied, appliedErr := store.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Txid: spend.TxID(), Topic: topic})
		if appliedErr != nil || applied {
			t.Errorf("submit recorded as applied for %s: applied=%v err=%v", topic, applied, appliedErr)
		}
	}
}

func knobScript(value script.Script) *script.Script { return &value }
