package main

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// spendOutputs is an unmined transaction spending the given outputs, with one
// output of zero satoshis.
func spendOutputs(spent ...transaction.Outpoint) func(parents map[chainhash.Hash]*transaction.Transaction) *transaction.Transaction {
	return func(parents map[chainhash.Hash]*transaction.Transaction) *transaction.Transaction {
		lock := script.Script{script.OpTRUE}
		empty := script.Script{}
		tx := transaction.NewTransaction()
		for i, o := range spent {
			tx.AddInputFromTx(parents[o.Txid], o.Index, nil)
			tx.Inputs[i].UnlockingScript = &empty
		}
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: &lock})
		return tx
	}
}

func shapeGenesis(t *testing.T, outputs int, sats ...uint64) *transaction.Transaction {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	amount := uint64(90_000 / uint64(outputs))
	if len(sats) > 0 {
		amount = sats[0]
	}
	outs := make([]*transaction.TransactionOutput, outputs)
	for i := range outs {
		outs[i] = &transaction.TransactionOutput{Satoshis: amount, LockingScript: &lock}
	}
	return overlaytest.SpendingTx(t, outs...)
}

// peakHeap samples the heap while fn runs and returns the peak above the heap
// before it started, in bytes.
func peakHeap(fn func()) uint64 {
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	fn()
	close(stop)
	<-done
	if p := peak.Load(); p > base.HeapInuse {
		return p - base.HeapInuse
	}
	return 0
}

// A diamond: the root spends two parents that both spend the same genesis. The
// topic admits one parent, and the root only when it spends an admitted coin.
// The graph is rebuilt in a fixed ancestors-first order, so the admitted parent
// is seen before the root every time; run with -count to catch an order that
// depends on map iteration.
func TestRealEngineAdmitsADiamondGraphInAncestorOrder(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	genesis := shapeGenesis(t, 2)
	parents := map[chainhash.Hash]*transaction.Transaction{*genesis.TxID(): genesis}
	a := spendOutputs(transaction.Outpoint{Txid: *genesis.TxID(), Index: 0})(parents)
	b := spendOutputs(transaction.Outpoint{Txid: *genesis.TxID(), Index: 1})(parents)
	parents[*a.TxID()], parents[*b.TxID()] = a, b
	root := spendOutputs(transaction.Outpoint{Txid: *a.TxID()}, transaction.Outpoint{Txid: *b.TxID()})(parents)
	submitGraphTx(t, source, sourceStore, root, 1000)
	rootOut := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	manager := graphTestManager{
		always:    map[chainhash.Hash]bool{*a.TxID(): true},
		needsCoin: map[chainhash.Hash]bool{*root.TxID(): true},
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)
	syncGraphTarget(t, source, target, canonicalGASPMux(source))
	if !held(t, targetStore, rootOut) {
		t.Fatal("a diamond root that needs an admitted ancestor was not held")
	}
}

// A tree graph of normal size is admitted whole.
func TestRealEngineAdmitsATreeGraphAtNormalSize(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	g1, g2 := shapeGenesis(t, 1, 90_000), shapeGenesis(t, 1, 91_000)
	parents := map[chainhash.Hash]*transaction.Transaction{*g1.TxID(): g1, *g2.TxID(): g2}
	a := spendOutputs(transaction.Outpoint{Txid: *g1.TxID()})(parents)
	b := spendOutputs(transaction.Outpoint{Txid: *g2.TxID()})(parents)
	parents[*a.TxID()], parents[*b.TxID()] = a, b
	root := spendOutputs(transaction.Outpoint{Txid: *a.TxID()}, transaction.Outpoint{Txid: *b.TxID()})(parents)
	submitGraphTx(t, source, sourceStore, root, 1000)
	rootOut := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	manager := graphTestManager{
		always:    map[chainhash.Hash]bool{*a.TxID(): true, *b.TxID(): true},
		needsCoin: map[chainhash.Hash]bool{*root.TxID(): true},
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)
	syncGraphTarget(t, source, target, canonicalGASPMux(source))
	if !held(t, targetStore, rootOut) {
		t.Fatal("a tree root was not held")
	}
}

// An ancestor in the graph that the topic does not admit supplies no coin to a
// descendant: the root needs a coin, its only ancestor is not admitted, so it
// is not held. (Counting every node of the graph as a coin would admit it.)
func TestRealEngineAnUnadmittedAncestorSuppliesNoCoin(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	ancestor := shapeGenesis(t, 1)
	root := unminedSpend(ancestor, 80_000)
	submitGraphTx(t, source, sourceStore, root, 1000)
	rootOut := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	manager := graphTestManager{needsCoin: map[chainhash.Hash]bool{*root.TxID(): true}}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)
	syncGraphTarget(t, source, target, canonicalGASPMux(source))
	if held(t, targetStore, rootOut) {
		t.Fatal("a root was admitted on a coin its topic never admitted")
	}
}

func ladderStep(parent *transaction.Transaction, inputs int) *transaction.Transaction {
	lock := script.Script{script.OpTRUE}
	empty := script.Script{}
	tx := transaction.NewTransaction()
	for i := 0; i < inputs; i++ {
		tx.AddInputFromTx(parent, uint32(i), nil)
		tx.Inputs[i].UnlockingScript = &empty
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: &lock})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: &lock})
	return tx
}

// A ladder DAG (each rung spends both outputs of the one below) has 2^depth
// paths to the root. The graph is rebuilt in linear time and memory, so the
// sync stays fast and small instead of hydrating every path.
func TestRealEngineLadderGraphIsBoundedInTimeAndMemory(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	tx := shapeGenesis(t, 2)
	for i := 0; i < 22; i++ {
		tx = ladderStep(tx, 2)
	}
	submitGraphTx(t, source, sourceStore, tx, 1000)
	manager := graphTestManager{always: map[chainhash.Hash]bool{*tx.TxID(): true}}
	target, _ := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)
	start := time.Now()
	peak := peakHeap(func() { syncGraphTarget(t, source, target, canonicalGASPMux(source)) })
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("ladder sync took %v", elapsed)
	}
	if peak > 100<<20 {
		t.Fatalf("ladder sync peaked %d MB over the baseline heap", peak>>20)
	}
}

func paddedSpend(parent *transaction.Transaction, pad int) *transaction.Transaction {
	tx := unminedSpend(parent, 0)
	ret := &script.Script{}
	_ = ret.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = ret.AppendPushData(make([]byte, pad))
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ret})
	return tx
}

// A chain of large transactions is refused as an item (over the per-root
// budget) in bounded time and memory, and is not held.
func TestRealEngineAPaddedChainIsRefusedWithinBounds(t *testing.T) {
	for _, c := range []struct{ depth, pad int }{{100, 200_000}, {100, 20_000}} {
		source, sourceStore := newMemberSyncEngine(t, false)
		tx := shapeGenesis(t, 1)
		for i := 0; i < c.depth; i++ {
			tx = paddedSpend(tx, c.pad)
		}
		submitGraphTx(t, source, sourceStore, tx, 1000)
		rootOut := transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
		manager := graphTestManager{always: map[chainhash.Hash]bool{*tx.TxID(): true}}
		target, targetStore := newStandardSyncTarget(t)
		target.RegisterTopicManager(memberSyncTestTopic, manager)
		start := time.Now()
		peak := peakHeap(func() { syncGraphTarget(t, source, target, canonicalGASPMux(source)) })
		if elapsed := time.Since(start); elapsed > 90*time.Second {
			t.Fatalf("depth %d pad %d: sync took %v", c.depth, c.pad, elapsed)
		}
		if peak > 400<<20 {
			t.Fatalf("depth %d pad %d: peaked %d MB over the baseline heap", c.depth, c.pad, peak>>20)
		}
		if held(t, targetStore, rootOut) {
			t.Fatalf("depth %d pad %d: an over-budget chain was held", c.depth, c.pad)
		}
	}
}
