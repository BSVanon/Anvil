package v3engine

import (
	"context"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// anchorFixture is root -> middle -> funding, funding proven, none held.
func anchorFixture(t *testing.T) (root, middle *transaction.Transaction) {
	t.Helper()
	var err error
	_, middle, _, err = transaction.ParseBeef(uniqueDeclaredBEEF(t, 701))
	if err != nil || middle == nil || len(middle.Inputs) != 1 || middle.Inputs[0].SourceTransaction == nil || middle.Inputs[0].SourceTransaction.MerklePath == nil {
		t.Fatalf("fixture shape: %v", err)
	}
	lock := script.Script{script.OpTRUE}
	empty := script.Script{}
	root = transaction.NewTransaction()
	root.AddInputFromTx(middle, 0, nil)
	root.Inputs[0].UnlockingScript = &empty
	root.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	return root, middle
}

// An ancestor in the graph that the topic does not admit supplies no coin: a
// root that needs a coin is refused at the anchor check. When the topic does
// admit the ancestor, the same graph's root is admitted.
func TestAnchorCheckCountsOnlyAdmittedGraphCoins(t *testing.T) {
	for _, test := range []struct {
		name     string
		admitMid bool
	}{{"ancestor not admitted", false}, {"ancestor admitted", true}} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStallingEngine(t)
			root, middle := anchorFixture(t)
			funding := middle.Inputs[0].SourceTransaction
			const topic = "tm_coin_anchor"
			admits := map[chainhash.Hash]bool{}
			if test.admitMid {
				admits[*middle.TxID()] = true
			}
			// The root needs a coin; the middle transaction is admitted only
			// when the test says so and the funding is never admitted.
			fixture.eng.RegisterTopicManager(topic, coinGate{admits: admits, root: *root.TxID()})
			graphID := &transaction.Outpoint{Txid: *root.TxID(), Index: 0}
			proof := funding.MerklePath.Hex()
			storage := NewGASPStorage(topic, fixture.eng, nil)
			for _, node := range []*gasp.Node{
				{GraphID: graphID, RawTx: root.Hex(), OutputIndex: 0},
				{GraphID: graphID, RawTx: middle.Hex(), OutputIndex: 0},
				{GraphID: graphID, RawTx: funding.Hex(), OutputIndex: middle.Inputs[0].SourceTxOutIndex, Proof: &proof},
			} {
				if err := storage.AppendToGraph(context.Background(), node, nil); err != nil {
					t.Fatal(err)
				}
			}
			err := storage.ValidateGraphAnchor(context.Background(), graphID)
			if test.admitMid && err != nil {
				t.Fatalf("a root with an admitted graph ancestor was refused: %v", err)
			}
			if !test.admitMid && !errors.Is(err, engine.ErrGraphNoTopicalAdmittance) {
				t.Fatalf("a root whose only ancestor is not admitted: err = %v, want ErrGraphNoTopicalAdmittance", err)
			}
		})
	}
}

// coinGate admits the transactions in admits outright, and the root only with
// a previous coin.
type coinGate struct {
	admits map[chainhash.Hash]bool
	root   chainhash.Hash
}

func (m coinGate) IdentifyAdmissibleOutputs(_ context.Context, _ *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	if m.admits[*txid] || (*txid == m.root && len(previousCoins) > 0) {
		return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
	}
	return overlay.AdmittanceInstructions{}, nil
}
func (coinGate) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (coinGate) GetDocumentation() string       { return "" }
func (coinGate) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }
