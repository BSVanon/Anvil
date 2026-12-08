package wallet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// fakeSpends is a script-verified spend checker with set answers. An
// outpoint without an answer is unknown.
type fakeSpends struct {
	mu         sync.Mutex
	results    map[string]spendwatch.DetailedResult
	calls      int
	fresh      map[string]spendwatch.DetailedResult // CheckDetailedFresh's answers, over results
	freshCalls int
}

func newFakeSpends() *fakeSpends {
	return &fakeSpends{results: map[string]spendwatch.DetailedResult{}}
}

func (f *fakeSpends) unspent(outpoint string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[outpoint] = spendwatch.DetailedResult{Status: spendwatch.StatusUnspent}
}

func (f *fakeSpends) spentBy(outpoint, txid string, confirmed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[outpoint] = spendwatch.DetailedResult{Status: spendwatch.StatusSpent,
		SpentBy: &spendwatch.SpentBy{TxID: txid, Confirmed: confirmed}}
}

func (f *fakeSpends) CheckDetailed(_ context.Context, outpoint string) (spendwatch.DetailedResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if result, ok := f.results[outpoint]; ok {
		return result, nil
	}
	return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown}, nil
}

// fakeReconcileStore is an in-memory toolbox storage as the reconciler uses
// it. Its status update behaves like the toolbox's: MINED completes a known
// transaction, DOUBLE_SPEND_ATTEMPTED fails it, a terminal one is left alone.
type fakeReconcileStore struct {
	mu     sync.Mutex
	rows   []*entity.Transaction
	known  map[string]*entity.KnownTx
	kv     map[string][]byte
	events []wdk.BroadcastStatusEvent
	nextID uint
	scope  []*entity.Transaction // the pending rows in ID order; nil when stale
	// failed is the failed rows in ID order, rebuilt with scope, and outs the
	// outputs and fundable rows (reconcile_fake_outputs_test.go).
	failed []*entity.Transaction
	outs   fakeOutputs

	update  func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error)
	setFail func(key string) error

	pageCalls, maxPage, maxKnownIDs, maxWalletIDs, maxReturned int
}

func newFakeReconcileStore() *fakeReconcileStore {
	return &fakeReconcileStore{known: map[string]*entity.KnownTx{}, kv: map[string][]byte{}}
}

func (s *fakeReconcileStore) add(row *entity.Transaction, known *entity.KnownTx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	row.ID = s.nextID
	s.rows = append(s.rows, row)
	s.scope = nil
	if known != nil {
		s.known[known.TxID] = known
	}
}

// pending is the in-scope rows in ID order (rows are added in ID order).
func (s *fakeReconcileStore) pending() []*entity.Transaction {
	if s.scope == nil {
		s.scope, s.failed = []*entity.Transaction{}, []*entity.Transaction{}
		for _, row := range s.rows {
			if inReconcileScope(row.Status) {
				s.scope = append(s.scope, row)
			}
			if row.Status == wdk.TxStatusFailed {
				s.failed = append(s.failed, row)
			}
		}
	}
	return s.scope
}

func (s *fakeReconcileStore) PendingPage(_ context.Context, offset, limit int) ([]*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageCalls++
	s.maxPage = max(s.maxPage, limit)
	rows := s.pending()
	if offset >= len(rows) {
		return nil, nil
	}
	rows = rows[offset:min(offset+limit, len(rows))]
	out := make([]*entity.Transaction, len(rows))
	for i, row := range rows {
		copied := *row
		out[i] = &copied
	}
	s.maxReturned = max(s.maxReturned, len(out))
	return out, nil
}

func (s *fakeReconcileStore) PendingCount(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.pending())), nil
}

func (s *fakeReconcileStore) WalletTxs(_ context.Context, txids []string) (map[string]*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxWalletIDs = max(s.maxWalletIDs, len(txids))
	want := make(map[string]bool, len(txids))
	for _, txid := range txids {
		want[txid] = true
	}
	out := map[string]*entity.Transaction{}
	for _, row := range s.rows {
		if row.TxID != nil && want[*row.TxID] {
			copied := *row
			out[*row.TxID] = &copied
		}
	}
	return out, nil
}

func (s *fakeReconcileStore) KnownTxs(_ context.Context, txids []string) (map[string]*entity.KnownTx, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxKnownIDs = max(s.maxKnownIDs, len(txids))
	out := map[string]*entity.KnownTx{}
	for _, txid := range txids {
		if known := s.known[txid]; known != nil {
			copied := *known
			out[txid] = &copied
		}
	}
	return out, nil
}

func (s *fakeReconcileStore) OldestSweep(_ context.Context, description string) (*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.pending() {
		if hasLabel(row.Labels, sweepLabel) && row.Description == description {
			copied := *row
			return &copied, nil
		}
	}
	return nil, nil
}

func (s *fakeReconcileStore) GetKeyValue(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.kv[key]
	return value, ok, nil
}

func (s *fakeReconcileStore) SetKeyValue(_ context.Context, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setFail != nil {
		if err := s.setFail(key); err != nil {
			return err
		}
	}
	s.kv[key] = append([]byte(nil), value...)
	return nil
}

func (s *fakeReconcileStore) ProcessExternalTxStatusUpdate(_ context.Context, ev wdk.BroadcastStatusEvent) ([]wdk.TxSynchronizedStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	if s.update != nil {
		if handled, statuses, err := s.update(ev); handled {
			return statuses, err
		}
	}
	known := s.known[ev.TxID]
	if known == nil || isTerminalKnownStatus(known.Status) {
		return nil, nil
	}
	var txStatus wdk.TxStatus
	switch ev.Status {
	case reconcileStatusMined:
		known.Status, txStatus = wdk.ProvenTxStatusCompleted, wdk.TxStatusCompleted
	case reconcileStatusDoubleSpend:
		if len(ev.CompetingTxs) == 0 || ev.CompetingTxs[0] == "" {
			return nil, errors.New("double spend without a competing tx")
		}
		known.Status, txStatus = wdk.ProvenTxStatusDoubleSpend, wdk.TxStatusFailed
	default:
		return nil, fmt.Errorf("unexpected status %s", ev.Status)
	}
	for _, row := range s.rows {
		if row.TxID != nil && *row.TxID == ev.TxID {
			row.Status = txStatus
			s.scope = nil
		}
	}
	return []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: known.Status}}, nil
}

func (s *fakeReconcileStore) status(txid string) wdk.TxStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.TxID != nil && *row.TxID == txid {
			return row.Status
		}
	}
	return ""
}

func (s *fakeReconcileStore) eventsFor(txid, status string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ev := range s.events {
		if ev.TxID == txid && ev.Status == status {
			n++
		}
	}
	return n
}

// reconcileHarness is a reconciler over the fake store, real services with a
// test header store, fake evidence and a fake spend checker.
type reconcileHarness struct {
	t      *testing.T
	svc    *AnvilServices
	ev     *fakeEvidence
	spends *fakeSpends
	store  *fakeReconcileStore
	r      *Reconciler
	sats   uint64
}

func newReconcileHarness(t *testing.T, cfg ReconcileConfig) *reconcileHarness {
	t.Helper()
	return newReconcileHarnessOn(t, cfg, tmpServices(t))
}

func newReconcileHarnessOn(t *testing.T, cfg ReconcileConfig, svc *AnvilServices) *reconcileHarness {
	t.Helper()
	ev := newFakeEvidence()
	svc.setChainEvidence(ev)
	h := &reconcileHarness{t: t, svc: svc, ev: ev, spends: newFakeSpends(), store: newFakeReconcileStore(), sats: 1000}
	if cfg.MinAge == 0 {
		cfg.MinAge = time.Nanosecond
	}
	h.r = newReconciler(h.store, svc, h.spends, cfg, &reconcileLineCounter{}, nil)
	h.r.pace = 0
	svc.SetStatusOverride(h.r.cache)
	return h
}

// reopen is a restart: a new reconciler over the same storage and services.
func (h *reconcileHarness) reopen(cfg ReconcileConfig) {
	if cfg.MinAge == 0 {
		cfg.MinAge = time.Nanosecond
	}
	h.r = newReconciler(h.store, h.svc, h.spends, cfg, &reconcileLineCounter{}, nil)
	h.r.pace = 0
	h.svc.SetStatusOverride(h.r.cache)
}

func (h *reconcileHarness) cycle() cycleOutcome {
	h.t.Helper()
	outcome, err := h.r.runCycle(context.Background())
	if err != nil {
		h.t.Fatalf("cycle: %v", err)
	}
	h.r.publish(outcome, nil)
	return outcome
}

// outpoint is an input reference: a txid in display hex and an output index.
type outpoint struct {
	txid string
	vout uint32
}

func (o outpoint) key() string { return fmt.Sprintf("%s_%d", o.txid, o.vout) }

func randomOutpoint(i int) outpoint {
	var hash chainhash.Hash
	copy(hash[:], fmt.Sprintf("external-coin-%08d-padding-padding", i))
	return outpoint{txid: hash.String()}
}

// spendTx is a transaction spending the outpoints, with one output whose
// amount makes each txid unique.
func (h *reconcileHarness) spendTx(inputs ...outpoint) *transaction.Transaction {
	h.t.Helper()
	tx := transaction.NewTransaction()
	tx.Version = 1
	for _, in := range inputs {
		hash, err := chainhash.NewHashFromHex(in.txid)
		if err != nil {
			h.t.Fatal(err)
		}
		tx.AddInput(&transaction.TransactionInput{SourceTXID: hash, SourceTxOutIndex: in.vout,
			UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber})
	}
	h.sats++
	lock, err := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	if err != nil {
		h.t.Fatal(err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: h.sats, LockingScript: lock})
	return tx
}

// addPending adds tx as a pending wallet transaction created an hour ago.
func (h *reconcileHarness) addPending(tx *transaction.Transaction, status wdk.TxStatus) string {
	txid := tx.TxID().String()
	h.store.add(&entity.Transaction{Status: status, TxID: &txid, CreatedAt: time.Now().Add(-time.Hour)},
		&entity.KnownTx{TxID: txid, Status: wdk.ProvenTxStatusUnmined, RawTx: tx.Bytes()})
	return txid
}

// mineConflict is a transaction X with a proof that checks against the local
// headers at depth confirmations below the tip, served by the fake evidence.
func (h *reconcileHarness) mineConflict(depth int) string {
	h.t.Helper()
	fx := provenFixture(h.t, h.svc, h.sats+500, h.svc.headerStore.Tip()+1)
	h.sats++
	root, err := fx.path.ComputeRoot(fx.tx.TxID())
	if err != nil {
		h.t.Fatal(err)
	}
	addStatusHeader(h.t, h.svc, root)
	for i := 1; i < depth; i++ {
		addStatusHeader(h.t, h.svc, &chainhash.Hash{byte(i), 0xfe})
	}
	h.ev.mu.Lock()
	h.ev.beef[fx.txid] = fx.beef
	h.ev.mu.Unlock()
	return fx.txid
}

func requireNo64Hex(t *testing.T, text string) {
	t.Helper()
	run := 0
	for _, r := range strings.ToLower(text) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			run++
			if run >= 64 {
				t.Fatalf("log output holds a 64-hex string:\n%s", text)
			}
			continue
		}
		run = 0
	}
}
