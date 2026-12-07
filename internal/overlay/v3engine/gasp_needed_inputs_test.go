package v3engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const neededInputsTopic = "tm_needed_inputs"

func newNeededInputsEngine(t *testing.T) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "storage"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	return &engine.Engine{Storage: store}, store
}

// unminedSpendNode is the GASP node a remote sends for an unmined transaction
// whose only input, the funding output, the receiving node has never seen.
func unminedSpendNode(t *testing.T) (*gasp.Node, transaction.Outpoint) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 1000, LockingScript: &lock})
	graphID := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	input := transaction.Outpoint{Txid: *overlaytest.FundingTx().TxID(), Index: 0}
	return &gasp.Node{GraphID: graphID, RawTx: tx.Hex(), OutputIndex: 0}, input
}

// The field failure, reproduced on the pinned engine: Anvil's storage answers
// a miss with engine.ErrNotFound, and the pinned strip fails the node on it,
// so the node (and its whole page) aborted with "not-found".
func TestPinnedGASPStorageFailsOnAnInputHeldOnlyByTheRemote(t *testing.T) {
	eng, _ := newNeededInputsEngine(t)
	node, _ := unminedSpendNode(t)
	_, err := engine.NewOverlayGASPStorage(neededInputsTopic, eng, nil).FindNeededInputs(context.Background(), node)
	if !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("pinned FindNeededInputs = %v, want the not-found abort this storage port replaces", err)
	}
}

// Anvil's GASP storage asks the remote for an input it does not hold, and
// drops one it does.
func TestGASPStorageRequestsAnInputItDoesNotHold(t *testing.T) {
	eng, store := newNeededInputsEngine(t)
	node, input := unminedSpendNode(t)
	storage := NewGASPStorage(neededInputsTopic, eng, nil)
	response, err := storage.FindNeededInputs(context.Background(), node)
	if err != nil {
		t.Fatalf("FindNeededInputs: %v", err)
	}
	if len(response.RequestedInputs) != 1 || response.RequestedInputs[input] == nil {
		t.Fatalf("requested inputs = %v, want only %s", response.RequestedInputs, input.String())
	}
	if err := store.InsertOutputs(context.Background(), neededInputsTopic, &input.Txid, []uint32{input.Index}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	response, err = storage.FindNeededInputs(context.Background(), node)
	if err != nil {
		t.Fatalf("FindNeededInputs with the input held: %v", err)
	}
	if len(response.RequestedInputs) != 0 {
		t.Fatalf("requested inputs = %v, want none once the input is held", response.RequestedInputs)
	}
}

type failingFindOutputStorage struct {
	engine.Storage
	err error
}

func (s failingFindOutputStorage) FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
	return nil, s.err
}

// Only a miss is read as "ask the remote". Any other storage failure still
// fails the node.
func TestGASPStorageStillFailsOnAStorageError(t *testing.T) {
	broken := errors.New("storage read failed")
	eng := &engine.Engine{Storage: failingFindOutputStorage{err: broken}}
	node, _ := unminedSpendNode(t)
	if _, err := NewGASPStorage(neededInputsTopic, eng, nil).FindNeededInputs(context.Background(), node); !errors.Is(err, broken) {
		t.Fatalf("FindNeededInputs = %v, want the storage error", err)
	}
}

// The fix is in the GASP storage only: the serving side's answer for a node
// this node does not hold is unchanged, a 404 with the "node not found" body.
func TestRequestForeignGASPNodeMissStillAnswersNodeNotFound(t *testing.T) {
	eng, _ := newNeededInputsEngine(t)
	node, _ := unminedSpendNode(t)
	body, err := json.Marshal(map[string]any{"graphID": node.GraphID.String(), "txid": node.GraphID.Txid.String(), "outputIndex": 0, "metadata": false})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/requestForeignGASPNode", bytes.NewReader(body))
	request.Header.Set("X-BSV-Topic", neededInputsTopic)
	recorder := httptest.NewRecorder()
	NewHandlers(eng).RequestForeignGASPNode(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}
	var envelope struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("body %q: %v", recorder.Body.String(), err)
	}
	if envelope.Status != "error" || envelope.Message != "node not found" {
		t.Fatalf("body = %+v, want status error and message %q", envelope, "node not found")
	}
}

// minedTopicManager answers the two topic manager calls FindNeededInputs makes
// for a mined node.
type minedTopicManager struct {
	engine.TopicManager
	admit  []uint32
	needed []*transaction.Outpoint
}

func (m minedTopicManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{OutputsToAdmit: m.admit}, nil
}

func (m minedTopicManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return m.needed, nil
}

func minedFundingNode(t *testing.T) (*gasp.Node, transaction.Outpoint) {
	t.Helper()
	tx := overlaytest.FundingTx()
	proof := tx.MerklePath.Hex()
	graphID := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	input := transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID, Index: tx.Inputs[0].SourceTxOutIndex}
	return &gasp.Node{GraphID: graphID, RawTx: tx.Hex(), OutputIndex: 0, Proof: &proof}, input
}

// The mined branch (gasp-storage.go:178-233 upstream): a mined node whose own
// output the topic manager admits asks for nothing; one it does not admit asks
// for the manager's needed inputs with metadata, minus any already held, and a
// held-elsewhere miss reads as "ask the remote".
func TestGASPStorageMinedNodeNeededInputs(t *testing.T) {
	node, input := minedFundingNode(t)
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "storage"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)

	admitting := engine.NewEngine(&engine.Config{Storage: store, Managers: map[string]engine.TopicManager{neededInputsTopic: minedTopicManager{admit: []uint32{0}, needed: []*transaction.Outpoint{&input}}}})
	response, err := NewGASPStorage(neededInputsTopic, admitting, nil).FindNeededInputs(context.Background(), node)
	if err != nil || len(response.RequestedInputs) != 0 {
		t.Fatalf("an admissible mined node asked for %v (err %v), want nothing", response, err)
	}

	needing := engine.NewEngine(&engine.Config{Storage: store, Managers: map[string]engine.TopicManager{neededInputsTopic: minedTopicManager{needed: []*transaction.Outpoint{&input}}}})
	storage := NewGASPStorage(neededInputsTopic, needing, nil)
	response, err = storage.FindNeededInputs(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	if data := response.RequestedInputs[input]; len(response.RequestedInputs) != 1 || data == nil || !data.Metadata {
		t.Fatalf("requested = %v, want %s with metadata", response.RequestedInputs, input.String())
	}
	if err := store.InsertOutputs(context.Background(), neededInputsTopic, &input.Txid, []uint32{input.Index}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	response, err = storage.FindNeededInputs(context.Background(), node)
	if err != nil || len(response.RequestedInputs) != 0 {
		t.Fatalf("with the input held: %v (err %v), want nothing requested", response, err)
	}
}
