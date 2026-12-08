package wallet

import (
	"context"
	"errors"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// fakeOutputs is the fake store's outputs and fundable index. Its
// RelinquishOutput behaves like the toolbox's (v0.192.3,
// UnlinkOutputFromBasketByOutpoint): the output is found by txid and vout
// (and basket, when one is named), its basket is unlinked, and its fundable
// row is deleted unless an action has reserved it.
type fakeOutputs struct {
	byTx   map[uint][]*entity.Output // by wallet transaction row id, in id order
	utxos  map[uint]*entity.UserUTXO // by output id
	nextID uint
	calls  []fakeRelinquish
	// relinquishErr, when set, answers a relinquish call before it applies.
	relinquishErr func(txid string, vout uint32) error

	failedCalls, maxFailedPage, maxOutputsPage, maxUTXOIDs int
}

type fakeRelinquish struct {
	basket, txid string
	vout         uint32
}

var errFakeOutputNotFound = errors.New("output not found")

func (s *fakeReconcileStore) FailedPage(_ context.Context, offset, limit int) ([]*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outs.failedCalls++
	s.outs.maxFailedPage = max(s.outs.maxFailedPage, limit)
	s.pending()
	rows := s.failed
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

func (s *fakeReconcileStore) FailedCount(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending()
	return int64(len(s.failed)), nil
}

func (s *fakeReconcileStore) TxOutputs(_ context.Context, txRowID uint, offset, limit int) ([]*entity.Output, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outs.maxOutputsPage = max(s.outs.maxOutputsPage, limit)
	outputs := s.outs.byTx[txRowID]
	if offset >= len(outputs) {
		return nil, nil
	}
	outputs = outputs[offset:min(offset+limit, len(outputs))]
	out := make([]*entity.Output, len(outputs))
	for i, output := range outputs {
		copied := *output
		out[i] = &copied
	}
	return out, nil
}

func (s *fakeReconcileStore) UserUTXOs(_ context.Context, outputIDs []uint) (map[uint]*entity.UserUTXO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outs.maxUTXOIDs = max(s.outs.maxUTXOIDs, len(outputIDs))
	out := make(map[uint]*entity.UserUTXO)
	for _, id := range outputIDs {
		if row := s.outs.utxos[id]; row != nil {
			copied := *row
			out[id] = &copied
		}
	}
	return out, nil
}

func (s *fakeReconcileStore) RelinquishOutput(_ context.Context, basket, txid string, vout uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outs.calls = append(s.outs.calls, fakeRelinquish{basket: basket, txid: txid, vout: vout})
	if s.outs.relinquishErr != nil {
		if err := s.outs.relinquishErr(txid, vout); err != nil {
			return err
		}
	}
	for _, row := range s.rows {
		if row.TxID == nil || *row.TxID != txid {
			continue
		}
		for _, output := range s.outs.byTx[row.ID] {
			if output.Vout != vout || (basket != "" && (output.BasketName == nil || *output.BasketName != basket)) {
				continue
			}
			output.BasketName = nil
			if utxo := s.outs.utxos[output.ID]; utxo != nil && utxo.ReservedByID == nil {
				delete(s.outs.utxos, output.ID)
			}
			return nil
		}
	}
	return errFakeOutputNotFound
}

// addOutput gives the wallet transaction txid an output vout, linked to
// basket ("" for none), with a fundable row when fundable. It returns the
// output's id.
func (h *reconcileHarness) addOutput(txid string, vout uint32, basket string, fundable bool) uint {
	h.t.Helper()
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outs.byTx == nil {
		s.outs.byTx, s.outs.utxos = map[uint][]*entity.Output{}, map[uint]*entity.UserUTXO{}
	}
	for _, row := range s.rows {
		if row.TxID == nil || *row.TxID != txid {
			continue
		}
		s.outs.nextID++
		output := &entity.Output{ID: s.outs.nextID, TransactionID: row.ID, TxID: &txid, Vout: vout, Spendable: true}
		if basket != "" {
			name := basket
			output.BasketName = &name
		}
		s.outs.byTx[row.ID] = append(s.outs.byTx[row.ID], output)
		if fundable {
			s.outs.utxos[output.ID] = &entity.UserUTXO{OutputID: output.ID, BasketName: basket, Satoshis: 1000}
		}
		return output.ID
	}
	h.t.Fatalf("no wallet row for %s", txid)
	return 0
}

// reserve marks output id's fundable row reserved by an action (by != 0),
// or releases it (by == 0).
func (h *reconcileHarness) reserve(id, by uint) {
	h.t.Helper()
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.outs.utxos[id]
	if row == nil {
		h.t.Fatalf("output %d has no fundable row", id)
	}
	row.ReservedByID = nil
	if by != 0 {
		row.ReservedByID = &by
	}
}

// spentBy marks output id as spent by the wallet transaction row by.
func (h *reconcileHarness) spentBy(id, by uint) {
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, outputs := range s.outs.byTx {
		for _, output := range outputs {
			if output.ID == id {
				output.SpentBy = &by
			}
		}
	}
}

// listed reports whether output id is still linked to a basket or fundable.
func (h *reconcileHarness) listed(id uint) bool {
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outs.utxos[id] != nil {
		return true
	}
	for _, outputs := range s.outs.byTx {
		for _, output := range outputs {
			if output.ID == id {
				return output.BasketName != nil
			}
		}
	}
	return false
}

func (h *reconcileHarness) relinquishCalls() int {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	return len(h.store.outs.calls)
}

// failByToolbox fails txid the way the toolbox does by itself: no dead
// record, its known row invalid.
func (h *reconcileHarness) failByToolbox(txid string) {
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.TxID != nil && *row.TxID == txid {
			row.Status = wdk.TxStatusFailed
		}
	}
	if known := s.known[txid]; known != nil {
		known.Status = wdk.ProvenTxStatusInvalid
	}
	s.scope = nil
}

// rowID is txid's wallet row id.
func (h *reconcileHarness) rowID(txid string) uint {
	h.t.Helper()
	s := h.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.TxID != nil && *row.TxID == txid {
			return row.ID
		}
	}
	h.t.Fatalf("no wallet row for %s", txid)
	return 0
}
