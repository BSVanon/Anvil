package storage

import (
	"errors"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// FocusView is the point-read subset of a single LevelDB snapshot. The caller
// owns the snapshot and must use that same view for the entire read.
type FocusView interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
	Has([]byte, *opt.ReadOptions) (bool, error)
}

// FocusClass describes the output's visibility, state or transaction availability.
type FocusClass uint8

const (
	_ FocusClass = iota
	Live
	Spent
	Absent
	Protected
	CorruptBEEF
	TooLarge
	Unreadable
)

type FocusOptions struct {
	WithTx  bool
	Public  bool
	MaxBEEF int // Maximum stored BEEF size to normalize when WithTx is set.
}

type Focus struct {
	Class FocusClass
	Tx    *transaction.Transaction // Set only for Live with WithTx.
}

// ReadFocusView classifies one output on the caller's snapshot. It checks
// protection first for public reads, reads the primary, then reads at most
// one BEEF for a live output if requested.
//
// LevelDB Get materializes the full value. The bound on fetched BEEF bytes
// in flight is the caller's concurrency times the largest storable BEEF.
// MaxBEEF only gates normalization after Get. The /submit body cap is 16 MiB
// (limits/submit.go:5). GASP budgets raw transaction and proof bytes per graph
// via overlay.gasp_max_graph_bytes (v3engine/gasp_graph_plan.go:16-33, 171-204),
// configurable up to 64 MiB (internal/config/operational.go:125). The exact
// maximum serialized BEEF GASP can store is UNCERTAIN. Storage itself has no
// BEEF size check in InsertOutputs.
func ReadFocusView(view FocusView, topic string, op *transaction.Outpoint, opts FocusOptions) (Focus, error) {
	if op == nil {
		return Focus{}, errors.New("storage: nil outpoint")
	}
	if opts.Public {
		protected, err := ReadOutputProtected(view, topic, op)
		if err != nil {
			return Focus{}, err
		}
		if protected {
			return Focus{Class: Protected}, nil
		}
	}
	state, err := ReadOutputState(view, topic, op)
	switch {
	case errors.Is(err, ErrUnreadableOutput):
		return Focus{Class: Unreadable}, nil
	case err != nil:
		return Focus{}, err
	case state == OutputAbsent:
		return Focus{Class: Absent}, nil
	case state == OutputSpent:
		return Focus{Class: Spent}, nil
	case !opts.WithTx:
		return Focus{Class: Live}, nil
	}

	blob, err := view.Get(beefKey(&op.Txid), nil)
	switch {
	case errors.Is(err, leveldb.ErrNotFound):
		return Focus{Class: CorruptBEEF}, nil
	case err != nil:
		return Focus{}, err
	case len(blob) > opts.MaxBEEF:
		return Focus{Class: TooLarge}, nil
	}
	beef, err := normalizedBeefFromBytes(blob, &op.Txid)
	if err != nil {
		return Focus{Class: CorruptBEEF}, nil
	}
	tx := beef.FindTransactionByHash(&op.Txid)
	if tx == nil || uint64(op.Index) >= uint64(len(tx.Outputs)) {
		return Focus{Class: CorruptBEEF}, nil
	}
	return Focus{Class: Live, Tx: tx}, nil
}
