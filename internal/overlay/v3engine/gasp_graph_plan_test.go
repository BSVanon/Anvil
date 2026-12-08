package v3engine

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// planProven is a transaction with a merkle path, so a graph can end in it
// without a funding ancestor: a proven node stops the hydration.
func planProven(t *testing.T, outputs int) (*transaction.Transaction, *gasp.Node) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	tx.Version = 7
	for i := 0; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	}
	isTxid := true
	hash := *tx.TxID()
	path := transaction.NewMerklePath(100, [][]*transaction.PathElement{{{Offset: 0, Hash: &hash, Txid: &isTxid}}})
	proof := path.Hex()
	return tx, &gasp.Node{RawTx: tx.Hex(), Proof: &proof}
}

// planSpend is an unproven transaction spending the given outputs of parent,
// with the given number of outputs, padded by pad bytes of data.
func planSpend(t *testing.T, parents map[*transaction.Transaction][]uint32, outputs, pad int) *transaction.Transaction {
	t.Helper()
	empty := script.Script{}
	lock := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	for parent, indexes := range parents {
		for _, index := range indexes {
			tx.AddInputFromTx(parent, index, nil)
			tx.Inputs[len(tx.Inputs)-1].UnlockingScript = &empty
		}
	}
	for i := 0; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	}
	if pad > 0 {
		ret := &script.Script{}
		_ = ret.AppendOpcodes(script.OpFALSE, script.OpRETURN)
		_ = ret.AppendPushData(make([]byte, pad))
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: ret})
	}
	return tx
}

// planRecord holds a node for each listed output of each transaction.
func planRecord(nodes map[*transaction.Transaction][]uint32, proven map[*transaction.Transaction]*gasp.Node) *graphRecord {
	record := &graphRecord{nodes: make(map[transaction.Outpoint]*gasp.Node)}
	for tx, indexes := range nodes {
		for _, index := range indexes {
			node := &gasp.Node{RawTx: tx.Hex(), OutputIndex: index}
			if p := proven[tx]; p != nil {
				node.Proof = p.Proof
			}
			record.nodes[transaction.Outpoint{Txid: *tx.TxID(), Index: index}] = node
		}
	}
	return record
}

// ladder is depth transactions, each spending both outputs of the one before,
// above a proven transaction with two outputs.
func ladder(t *testing.T, depth int) (*graphRecord, transaction.Outpoint) {
	t.Helper()
	tx, node := planProven(t, 2)
	nodes := map[*transaction.Transaction][]uint32{tx: {0, 1}}
	proven := map[*transaction.Transaction]*gasp.Node{tx: node}
	for i := 0; i < depth; i++ {
		tx = planSpend(t, map[*transaction.Transaction][]uint32{tx: {0, 1}}, 2, 0)
		nodes[tx] = []uint32{0, 1}
	}
	return planRecord(nodes, proven), transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
}

// A ladder of 60 rungs has 2^60 paths. The memoized build visits each rung
// once; the pinned recursion took 7 GB and 49 s at 23 rungs.
func TestGraphPlanBuildsALadderInLinearTime(t *testing.T) {
	record, root := ladder(t, 60)
	started := time.Now()
	plan, err := newGraphPlan(context.Background(), record, root, defaultGraphRebuildBytes)
	if err != nil {
		t.Fatal(err)
	}
	beef, err := plan.beef(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("a 60-rung ladder took %v to plan and build", elapsed)
	}
	parsed, _, _, err := transaction.ParseBeef(beef)
	if err != nil || len(parsed.Transactions) != 61 {
		t.Fatalf("beef holds %d transactions (%v), want the 60 rungs and the proven base", len(parsed.Transactions), err)
	}
}

// Ancestors come before the nodes that spend them, and the order is the same
// whatever order the record was filled in.
func TestGraphPlanOrdersAncestorsFirstAndDeterministically(t *testing.T) {
	genesis, proof := planProven(t, 2)
	a := planSpend(t, map[*transaction.Transaction][]uint32{genesis: {0}}, 1, 0)
	b := planSpend(t, map[*transaction.Transaction][]uint32{genesis: {1}}, 1, 0)
	root := planSpend(t, map[*transaction.Transaction][]uint32{a: {0}, b: {0}}, 1, 0)
	rootOut := transaction.Outpoint{Txid: *root.TxID()}
	var first []transaction.Outpoint
	for run := 0; run < 50; run++ {
		record := planRecord(map[*transaction.Transaction][]uint32{genesis: {0, 1}, a: {0}, b: {0}, root: {0}},
			map[*transaction.Transaction]*gasp.Node{genesis: proof})
		plan, err := newGraphPlan(context.Background(), record, rootOut, defaultGraphRebuildBytes)
		if err != nil {
			t.Fatal(err)
		}
		position := make(map[transaction.Outpoint]int)
		for i, at := range plan.order {
			position[at] = i
		}
		for at := range record.nodes {
			tx, _ := transaction.NewTransactionFromHex(record.nodes[at].RawTx)
			for _, input := range tx.Inputs {
				source := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
				if record.nodes[at].Proof == nil && position[source] >= position[at] {
					t.Fatalf("run %d: %s is planned before its ancestor %s", run, at, source)
				}
			}
		}
		if plan.order[len(plan.order)-1] != rootOut {
			t.Fatalf("run %d: the root is not last: %v", run, plan.order)
		}
		if first == nil {
			first = plan.order
		}
		for i := range first {
			if plan.order[i] != first[i] {
				t.Fatalf("run %d: the order changed: %v then %v", run, first, plan.order)
			}
		}
	}
}

// A chain whose distinct ancestry, summed over its nodes, is over the limit is
// refused before any BEEF is built, however small each rung is on its own.
func TestGraphPlanRefusesAChainOverTheRebuildBound(t *testing.T) {
	tx, proof := planProven(t, 1)
	first := tx
	nodes := map[*transaction.Transaction][]uint32{tx: {0}}
	for i := 0; i < 100; i++ {
		tx = planSpend(t, map[*transaction.Transaction][]uint32{tx: {0}}, 1, 20_000)
		nodes[tx] = []uint32{0}
	}
	record := planRecord(nodes, map[*transaction.Transaction]*gasp.Node{first: proof})
	root := transaction.Outpoint{Txid: *tx.TxID()}
	started := time.Now()
	if _, err := newGraphPlan(context.Background(), record, root, defaultGraphRebuildBytes); !errors.Is(err, ErrGASPGraphTooCostly) {
		t.Fatalf("a 100-deep padded chain (about 100 MB of BEEFs) was not refused: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("the refusal took %v", elapsed)
	}
	if _, err := newGraphPlan(context.Background(), record, root, 1<<40); err != nil {
		t.Fatalf("the same graph under a high limit: %v", err)
	}
}

func TestGraphPlanRefusesAMissingInputAndAMissingRoot(t *testing.T) {
	genesis, _ := planProven(t, 1)
	child := planSpend(t, map[*transaction.Transaction][]uint32{genesis: {0}}, 1, 0)
	childOut := transaction.Outpoint{Txid: *child.TxID()}
	record := planRecord(map[*transaction.Transaction][]uint32{child: {0}}, nil)
	if _, err := newGraphPlan(context.Background(), record, childOut, defaultGraphRebuildBytes); !errors.Is(err, engine.ErrRequiredInputNodeNotFoundInTempGraph) {
		t.Fatalf("missing input: %v", err)
	}
	if _, err := newGraphPlan(context.Background(), record, transaction.Outpoint{Txid: chainhash.HashH([]byte("x"))}, defaultGraphRebuildBytes); !errors.Is(err, engine.ErrUnableToFindRootNodeInGraph) {
		t.Fatalf("missing root: %v", err)
	}
	if _, err := newGraphPlan(context.Background(), nil, childOut, defaultGraphRebuildBytes); !errors.Is(err, engine.ErrMissingInput) {
		t.Fatalf("no record: %v", err)
	}
}

func TestGraphPlanStopsOnACancelledContext(t *testing.T) {
	record, root := ladder(t, 5)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newGraphPlan(ctx, record, root, defaultGraphRebuildBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("plan on a cancelled context: %v", err)
	}
	plan, err := newGraphPlan(context.Background(), record, root, defaultGraphRebuildBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.beef(ctx, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("beef on a cancelled context: %v", err)
	}
}

func TestSaturatingAddDoesNotOverflow(t *testing.T) {
	if got := saturatingAdd(math.MaxInt64-1, 5); got != math.MaxInt64 {
		t.Fatalf("saturatingAdd overflowed to %d", got)
	}
	if got := saturatingAdd(2, 3); got != 5 {
		t.Fatalf("saturatingAdd(2, 3) = %d", got)
	}
}

// What a graph's anchor check asks the topic manager is a question, not a
// submit: a dry run leaves no intent and marks nothing dirty, where the same
// call outside it, with no attempt token, marks the declared index dirty.
func TestDryRunAdmissionMarksNothingDirty(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	manager, ok := fixture.eng.GetTopicManager(commitDeclaredTopic)
	if !ok {
		t.Fatal("declared manager is not registered")
	}
	beef, tx, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 501))
	if err != nil || tx == nil {
		t.Fatalf("parse: %v", err)
	}
	admit, err := manager.IdentifyAdmissibleOutputs(withDryRun(context.Background()), beef, txid, nil)
	if err != nil || len(admit.OutputsToAdmit) == 0 {
		t.Fatalf("the dry run admitted %v (%v), want the output the declaration matches", admit.OutputsToAdmit, err)
	}
	assertPending(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("a dry run marked the index dirty: dirty=%v error=%v", dirty, err)
	}
	if got := health.Default.Snapshot().DeclaredReindexSuggested; len(got) != 0 {
		t.Fatalf("a dry run suggested a reindex: %v", got)
	}
	if _, err := manager.IdentifyAdmissibleOutputs(context.Background(), beef, txid, nil); err != nil {
		t.Fatal(err)
	}
	assertDirtyAndSuggested(t, service)
}

// The anchor check itself runs the topic manager as a dry run: it admits the
// graph's root, and the declared index is neither marked dirty nor given an
// intent (a real submit does the bookkeeping, once, in the finalizing step).
func TestAnchorCheckLeavesTheDeclaredIndexClean(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	_, tx, _, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 601))
	if err != nil || tx == nil || len(tx.Inputs) != 1 || tx.Inputs[0].SourceTransaction == nil || tx.Inputs[0].SourceTransaction.MerklePath == nil {
		t.Fatalf("fixture shape: %v", err)
	}
	funding := tx.Inputs[0].SourceTransaction
	root := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	proof := funding.MerklePath.Hex()
	storage := NewGASPStorage(commitDeclaredTopic, fixture.eng, nil)
	for _, node := range []*gasp.Node{
		{GraphID: root, RawTx: tx.Hex(), OutputIndex: 0},
		{GraphID: root, RawTx: funding.Hex(), OutputIndex: tx.Inputs[0].SourceTxOutIndex, Proof: &proof},
	} {
		if err := storage.AppendToGraph(context.Background(), node, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.ValidateGraphAnchor(context.Background(), root); err != nil {
		t.Fatalf("the declared topic should admit the root: %v", err)
	}
	assertPending(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("the anchor check marked the index dirty: dirty=%v error=%v", dirty, err)
	}
	if got := health.Default.Snapshot().DeclaredReindexSuggested; len(got) != 0 {
		t.Fatalf("the anchor check suggested a reindex: %v", got)
	}
}
