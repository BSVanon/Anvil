package wallet

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// markedChain adds a failed root spending inputs, then length-1 members each
// spending the one before; the last keeps listed change. It returns the root.
func (h *reconcileHarness) markedChain(length int, inputs ...outpoint) string {
	h.t.Helper()
	root := h.addFailed(h.spendTx(inputs...))
	prev, out := root, h.addOutput(root, 0, "", false)
	for i := 1; i < length; i++ {
		txid := h.addFailed(h.spendTx(outpoint{txid: prev}))
		h.spentBy(out, h.rowID(txid))
		if i == length-1 {
			h.addOutput(txid, 0, "default", true)
		} else {
			out = h.addOutput(txid, 0, "", false)
		}
		prev = txid
	}
	return root
}

// unheadedConflict is a transaction X whose proof names a block this node's
// headers do not hold: the header at that height has another merkle root,
// six deep. Its proof cannot be checked.
func (h *reconcileHarness) unheadedConflict() string {
	h.t.Helper()
	fx := provenFixture(h.t, h.svc, h.sats+500, h.svc.headerStore.Tip()+1)
	h.sats++
	addStatusHeader(h.t, h.svc, &chainhash.Hash{0xee, 0x01})
	for i := 1; i < 6; i++ {
		addStatusHeader(h.t, h.svc, &chainhash.Hash{byte(i), 0xfc})
	}
	h.ev.mu.Lock()
	h.ev.beef[fx.txid] = fx.beef
	h.ev.mu.Unlock()
	return fx.txid
}

// deadRecords is every stored dead record by txid.
func (h *reconcileHarness) deadRecords() map[string]DeadTxRecord {
	h.t.Helper()
	out := map[string]DeadTxRecord{}
	for key, value := range h.kvWithPrefix(reconcileDeadPrefix) {
		var record DeadTxRecord
		if err := json.Unmarshal([]byte(value), &record); err != nil {
			h.t.Fatal(err)
		}
		out[key[len(reconcileDeadPrefix):]] = record
	}
	return out
}

// proofFetches counts the evidence's proof fetches by txid, over the
// harness's fake evidence.
type proofFetches struct {
	chainEvidence
	mu    sync.Mutex
	byTxn map[string]int
}

func (p *proofFetches) FetchBEEFQuiet(ctx context.Context, txid string) ([]byte, string, error) {
	p.mu.Lock()
	p.byTxn[txid]++
	p.mu.Unlock()
	return p.chainEvidence.FetchBEEFQuiet(ctx, txid)
}

// take returns txid's fetches since the last take, and every txid's, then resets.
func (p *proofFetches) take(txid string) (fetches, all int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.byTxn {
		all += n
	}
	fetches = p.byTxn[txid]
	p.byTxn = map[string]int{}
	return fetches, all
}

// settleLayout is one layout of TestReconcileAcceleratedSettlementIsProofChecked
// and the cold pass and first accelerated cycle it must give.
type settleLayout struct {
	name    string
	cfg     ReconcileConfig
	pending bool
	shared  int // inputs A and B share
	members int // C's marked chain above A
	others  int // B's further external inputs, unspent, after W
	// The cold pass: B is too wide once and the members are marked, none
	// skipped. The first accelerated cycle: its pending rows examined, its
	// lookups, the members skipped, and one fetch of X's proof.
	coldPending, accelPending, accelLookups int
}

// TestReconcileAcceleratedSettlementIsProofChecked pins the amended settling
// rule: settling may change when a failed transaction's verdict is reached,
// never what it rests on. Layouts where a skip lets B share a cycle's
// spend checks it would not have shared without settling: the review's
// failed rows A, C, B (A spends U and V, C spends A and is marked, B spends
// U, V and W; batch 2, lookups 7); a pending page that checks U, V and Z
// in B's cycle (pending P, Q, R and failed A, C, B; batch 2, lookups 9);
// and the defaults, A spending three shared inputs below 99 marked members
// and B spending 25 external inputs, those three among them. W is spent by
// X, confirmed, once the cold pass has marked the members. The cold pass and
// the first accelerated cycle are checked on their own: the cold pass finds
// B too wide and skips nothing; the first accelerated cycle reads its
// pending rows, skips every member and tries X's proof exactly once. B is
// recorded dead and its change released only when X's proof checks against
// this node's headers at the conflict depth; its record names X, the depth
// and X's pinned block. With X's proof missing, or its block not this
// node's, B is never settled, whatever the cycle's cache holds.
func TestReconcileAcceleratedSettlementIsProofChecked(t *testing.T) {
	for _, layout := range []settleLayout{
		{"failed rows A C B", ReconcileConfig{Batch: 2, Lookups: 7}, false, 2, 1, 0, 0, 0, 6},
		{"pending page", ReconcileConfig{Batch: 2, Lookups: 9}, true, 3, 1, 0, 3, 2, 8},
		{"defaults", ReconcileConfig{}, false, 3, 99, 21, 0, 0, 28},
	} {
		for _, conflict := range []string{"verified", "proof missing", "block not ours"} {
			t.Run(layout.name+"/"+conflict, func(t *testing.T) {
				h := newReconcileHarness(t, layout.cfg)
				store := h.counting()
				fetches := &proofFetches{chainEvidence: h.ev, byTxn: map[string]int{}}
				h.svc.setChainEvidence(fetches)
				var shared, others []outpoint
				for i := 0; i < layout.shared; i++ {
					shared = append(shared, randomOutpoint(5600+i))
					h.spends.unspent(shared[i].key())
				}
				w := randomOutpoint(5610)
				for i := 0; i < layout.others; i++ {
					others = append(others, randomOutpoint(5611+i))
					h.spends.unspent(others[i].key())
				}
				if layout.pending {
					P := h.addPending(h.spendTx(shared...), wdk.TxStatusUnproven)
					Q := h.addPending(h.spendTx(outpoint{txid: P}), wdk.TxStatusUnproven)
					h.addPending(h.spendTx(outpoint{txid: Q}), wdk.TxStatusUnproven)
				}
				h.markedChain(1+layout.members, shared...)
				B := h.addFailed(h.spendTx(append(append(append([]outpoint(nil), shared...), w), others...)...))
				change := h.addOutput(B, 0, "default", true)
				start := time.Now()
				before := h.r.Snapshot().Totals
				h.fillPass(store, start, 0) // marks the members; W still unknown
				after := h.r.Snapshot().Totals
				cold := ReconcileCounts{TooWide: after.TooWide - before.TooWide, Examined: after.Examined - before.Examined,
					BackfillTerminalSkipped: after.BackfillTerminalSkipped - before.BackfillTerminalSkipped,
					BackfillTerminalMarked:  after.BackfillTerminalMarked - before.BackfillTerminalMarked}
				if cold.TooWide != 1 || cold.BackfillTerminalSkipped != 0 || cold.BackfillTerminalMarked != layout.members ||
					cold.Examined != layout.coldPending {
					t.Fatalf("cold pass: too wide %d, skipped %d, marked %d, pending examined %d; want 1, 0, %d, %d",
						cold.TooWide, cold.BackfillTerminalSkipped, cold.BackfillTerminalMarked, cold.Examined,
						layout.members, layout.coldPending)
				}
				var X string
				switch conflict {
				case "verified":
					X = h.mineConflict(6)
				case "proof missing":
					X = randomOutpoint(5620).txid
				default:
					X = h.unheadedConflict()
				}
				h.spends.spentBy(w.key(), X, true)
				fetches.take(X)
				h.clockAll(start, 3)
				store.take()
				accel := h.cycle()
				xFetches, allFetches := fetches.take(X)
				if accel.counts.BackfillTerminalSkipped != layout.members || accel.counts.Examined != layout.accelPending ||
					accel.counts.Lookups != layout.accelLookups || xFetches != 1 || allFetches != 1 {
					t.Fatalf("first accelerated cycle: skipped %d, pending examined %d, lookups %d, X's proof tried %d (%d in all); "+
						"want %d, %d, %d, once", accel.counts.BackfillTerminalSkipped, accel.counts.Examined, accel.counts.Lookups,
						xFetches, allFetches, layout.members, layout.accelPending, layout.accelLookups)
				}
				for i := 0; (accel.fill == nil || !accel.fill.ended) && i < 10_000; i++ {
					accel = h.cycle()
				}
				if accel.fill == nil || !accel.fill.ended {
					t.Fatal("the first accelerated backfill pass never ended")
				}
				for pass := 2; pass <= 3; pass++ {
					h.fillPass(store, start, 3*pass)
				}
				records := h.deadRecords()
				for txid, record := range records {
					if record.Root != X || record.Depth < 6 || record.RootBlock == "" || record.RootHeight == 0 {
						t.Fatalf("%s's record %+v does not carry X's checked, pinned conflict", txid, record)
					}
					pin := conflictPin{hash: record.RootBlock, height: record.RootHeight}
					if !h.svc.pinHolds(pin, 6) {
						t.Fatalf("%s's record pins a block that is not this node's at depth 6: %+v", txid, record)
					}
				}
				_, recorded := records[B]
				if conflict == "verified" {
					if !recorded || h.listed(change) || len(records) != 1 {
						t.Fatalf("B on a verified conflict: records %v, change listed %v", records, h.listed(change))
					}
					return
				}
				if len(records) != 0 || !h.listed(change) || h.relinquishCalls() != 0 {
					t.Fatalf("B settled without a checked conflict proof: records %v, listed %v", records, h.listed(change))
				}
				if record, err := readDeadRecord(context.Background(), h.store, B); err != nil || record != nil {
					t.Fatalf("B's record %+v (%v)", record, err)
				}
			})
		}
	}
}
