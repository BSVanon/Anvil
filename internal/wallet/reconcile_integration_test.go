package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// flipEvidence answers "not found" for a txid's first probes, then a
// sighting: a broadcaster reporting T between the reconciler's probe and
// the toolbox's network re-check.
type flipEvidence struct {
	*fakeEvidence
	mu     sync.Mutex
	left   map[string]int
	probed map[string]int
}

func (f *flipEvidence) ProbeTxSources(ctx context.Context, txid string) []spv.TxSourceAnswer {
	f.mu.Lock()
	f.probed[txid]++
	n, ok := f.left[txid]
	if ok && n > 0 {
		f.left[txid] = n - 1
	}
	f.mu.Unlock()
	if ok && n == 0 {
		return []spv.TxSourceAnswer{arcSaid("SEEN_ON_NETWORK"), wocNotFound()}
	}
	return f.fakeEvidence.ProbeTxSources(ctx, txid)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// phantomWallet is a real toolbox wallet shaped like the damaged node: F is
// a pending sweep of a coin that another transaction R spent, mined six
// deep; T1 spends F's output and T2 spends T1's change; G is a pending
// transaction that was in fact mined.
type phantomWallet struct {
	nw            *NodeWallet
	ev            *flipEvidence
	spends        *fakeSpends
	F, T1, T2, G  string
	R             string
	fundingSource outpoint
}

func readKnownTx(t *testing.T, nw *NodeWallet, txid string) *transaction.Transaction {
	t.Helper()
	rows, err := nw.provider.KnownTxEntity().Read().TxIDs(txid).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("known tx: %d rows, %v", len(rows), err)
	}
	tx, err := transaction.NewTransactionFromBytes(rows[0].RawTx)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// mineAt gives tx a merkle path at the next header height, adds that header,
// and returns the proof BEEF and the height.
func mineAt(t *testing.T, svc *AnvilServices, tx *transaction.Transaction) ([]byte, uint32) {
	t.Helper()
	height := svc.headerStore.Tip() + 1
	yes, duplicate := true, true
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	root, err := path.ComputeRoot(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	beef, err := buildBEEFFromTx(tx, hex.EncodeToString(path.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	addStatusHeader(t, svc, root)
	return beef, height
}

func newPhantomWallet(t *testing.T) *phantomWallet {
	t.Helper()
	nw, _ := newStorageBroadcastWallet(t)
	p := &phantomWallet{nw: nw, spends: newFakeSpends()}
	p.ev = &flipEvidence{fakeEvidence: newFakeEvidence(), left: map[string]int{}, probed: map[string]int{}}
	nw.services.setChainEvidence(p.ev)

	p.F = fundStorageWallet(t, nw)
	p.T1 = sendFromStorageWallet(t, nw)
	p.T2 = sendFromStorageWallet(t, nw)
	p.G = fundStorageWallet(t, nw)
	if spent := readKnownTx(t, nw, p.T1).Inputs[0].SourceTXID.String(); spent != p.F {
		t.Fatalf("T1 spends %s, want F", spent)
	}
	if spent := readKnownTx(t, nw, p.T2).Inputs[0].SourceTXID.String(); spent != p.T1 {
		t.Fatalf("T2 spends %s, want T1", spent)
	}

	svc := nw.services
	gBEEF, gHeight := mineAt(t, svc, readKnownTx(t, nw, p.G))
	p.ev.beef[p.G] = gBEEF
	p.ev.set(p.G, arcMinedAt(gHeight), wocNotFound())

	source := readKnownTx(t, nw, p.F).Inputs[0]
	p.fundingSource = outpoint{txid: source.SourceTXID.String(), vout: source.SourceTxOutIndex}
	r := transaction.NewTransaction()
	r.Version = 1
	r.AddInput(&transaction.TransactionInput{SourceTXID: source.SourceTXID, SourceTxOutIndex: source.SourceTxOutIndex,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber})
	r.AddOutput(&transaction.TransactionOutput{Satoshis: 5, LockingScript: &script.Script{0x51}})
	rBEEF, _ := mineAt(t, svc, r)
	for i := 1; i < 6; i++ {
		addStatusHeader(t, svc, &chainhash.Hash{byte(i), 0xee})
	}
	p.R = r.TxID().String()
	p.ev.beef[p.R] = rBEEF
	p.spends.spentBy(p.fundingSource.key(), p.R, true)
	return p
}

func (p *phantomWallet) reconciler(t *testing.T) *Reconciler {
	t.Helper()
	r := newReconciler(providerReconcileStore{provider: p.nw.provider}, p.nw.services, p.spends,
		ReconcileConfig{MinAge: time.Nanosecond}, p.nw.reconcile.lines, p.nw.logger)
	r.pace = 0
	return r
}

func (p *phantomWallet) status(t *testing.T, txid string) wdk.TxStatus {
	t.Helper()
	rows, err := p.nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("wallet tx: %d rows, %v", len(rows), err)
	}
	return rows[0].Status
}

func (p *phantomWallet) requireClaimed(t *testing.T, txid string) {
	t.Helper()
	outputs, err := p.nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	claimed := 0
	for _, output := range outputs {
		if output.SpentBy != nil {
			claimed++
			if output.Spendable {
				t.Fatalf("%s:%d is claimed but spendable", txid, output.Vout)
			}
		}
	}
	if claimed == 0 {
		t.Fatalf("no output of %s is still claimed", txid)
	}
}

// TestReconcileRepairsPhantomWallet is the damaged-node shape on a real
// toolbox database: G completes; F fails on CONFLICT-D (R, six deep); T1 and
// T2 fail as dead descendants; the outputs they spent stay claimed; the
// toolbox's own double-spend lines are counted, and no info line names a
// transaction.
func TestReconcileRepairsPhantomWallet(t *testing.T) {
	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	p := newPhantomWallet(t)
	r := p.reconciler(t)
	p.nw.SetStatusOverride(r.cache)
	before := len(logs.String())
	r.cycle(context.Background())
	snap := r.Snapshot()

	for txid, want := range map[string]wdk.TxStatus{p.G: wdk.TxStatusCompleted, p.F: wdk.TxStatusFailed,
		p.T1: wdk.TxStatusFailed, p.T2: wdk.TxStatusFailed} {
		if got := p.status(t, txid); got != want {
			t.Fatalf("status %s, want %s; cycle %+v", got, want, snap.Cycle)
		}
	}
	c := snap.Cycle
	if c.Mined != 1 || c.FailedConflict != 1 || c.FailedAncestry != 2 || c.Errors != 0 || c.ToolboxLines == 0 {
		t.Fatalf("cycle counts %+v", c)
	}
	p.requireClaimed(t, p.F)
	p.requireClaimed(t, p.T1)
	for txid, ancestor := range map[string]string{p.F: "", p.T1: p.F, p.T2: p.T1} {
		record, err := p.nw.ReadDeadRecord(context.Background(), txid)
		if err != nil || record == nil || record.Root != p.R || record.Ancestor != ancestor {
			t.Fatalf("dead record %+v, %v", record, err)
		}
	}
	cycleLogs := logs.String()[before:]
	for _, line := range strings.Split(cycleLogs, "\n") {
		if strings.Contains(strings.ToLower(line), "double spend") {
			t.Fatalf("a toolbox double-spend line passed at info level: %s", line)
		}
		if strings.Contains(line, "wallet reconcile cycle") {
			requireNo64Hex(t, line)
		}
	}
	if !strings.Contains(cycleLogs, "wallet reconcile cycle") {
		t.Fatal("no cycle line logged")
	}
}

// TestReconcileVerdictCacheGovernsToolboxRecheck: the toolbox re-checks the
// network before it fails a transaction, and a broadcaster reports F seen
// between the reconciler's probe and that re-check. With the reconciler's
// verdict cache wired as the status override, the re-check answers from the
// reconciler's evidence and F fails. Without it, the re-check sees F, the
// toolbox keeps F, and the reconciler counts the verdict as not applied.
func TestReconcileVerdictCacheGovernsToolboxRecheck(t *testing.T) {
	for _, wired := range []bool{true, false} {
		name := map[bool]string{true: "override wired", false: "override bypassed"}[wired]
		t.Run(name, func(t *testing.T) {
			p := newPhantomWallet(t)
			p.ev.left[p.F] = 1 // the reconciler's probe sees nothing; every later probe sees F
			r := p.reconciler(t)
			if wired {
				p.nw.SetStatusOverride(r.cache)
			}
			outcome, err := r.runCycle(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			status := p.status(t, p.F)
			p.ev.mu.Lock()
			probed := p.ev.probed[p.F]
			p.ev.mu.Unlock()
			if wired != (probed == 1) {
				t.Fatalf("F probed %d times; the re-check probes upstream only without the override", probed)
			}
			if wired {
				if status != wdk.TxStatusFailed || outcome.counts.FailedConflict != 1 {
					t.Fatalf("F=%s counts=%+v", status, outcome.counts)
				}
				return
			}
			if status == wdk.TxStatusFailed || outcome.counts.FailedConflict != 0 || outcome.counts.Errors == 0 {
				t.Fatalf("F=%s counts=%+v; the re-check must keep F", status, outcome.counts)
			}
			if p.status(t, p.T1) == wdk.TxStatusFailed {
				t.Fatal("T1 failed although its parent's failure did not land")
			}
		})
	}
}

// TestStartReconcileWiresTheStatusOverride: StartReconcile puts the
// reconciler's verdict cache in front of the services' status answers, and
// Close removes it.
func TestStartReconcileWiresTheStatusOverride(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	if nw.ReconcileSnapshot().Enabled {
		t.Fatal("not started yet")
	}
	if err := nw.StartReconcile(ReconcileConfig{}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	if err := nw.StartReconcile(ReconcileConfig{}, newFakeSpends()); err == nil {
		t.Fatal("a second start must be refused")
	}
	slot := nw.services.statusOverride.Load()
	nw.reconcile.mu.Lock()
	r := nw.reconcile.reconciler
	nw.reconcile.mu.Unlock()
	if slot == nil || slot.override != StatusOverride(r.cache) {
		t.Fatal("the verdict cache is not the status override")
	}
	if !nw.ReconcileSnapshot().Enabled || !nw.ReconcileSnapshot().RepairActive() {
		t.Fatal("a started reconciler is enabled and active until a clean pass")
	}
	nw.Close()
	if nw.services.statusOverride.Load() != nil {
		t.Fatal("Close leaves the status override in place")
	}
}
