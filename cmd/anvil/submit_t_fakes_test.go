package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type submitTManager struct{}

func (submitTManager) IdentifyAdmissibleOutputs(_ context.Context, beef *transaction.Beef, id *chainhash.Hash, _ []uint32) (overlay.AdmittanceInstructions, error) {
	tx := beef.FindTransaction(id.String())
	var result overlay.AdmittanceInstructions
	if tx != nil && *id != *overlaytest.FundingTx().TxID() && len(tx.Outputs) != 0 && tx.Outputs[0].LockingScript.String() == "51" {
		result.OutputsToAdmit = []uint32{0}
	}
	return result, nil
}

func (submitTManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (submitTManager) GetDocumentation() string       { return "Test topic" }
func (submitTManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

var submitTCallbackError = errors.New("fixture lookup callback fault")

type submitTLookup struct {
	mu         sync.Mutex
	topic      string
	target     transaction.Outpoint
	failures   int // negative means persistent
	attempts   int
	spends     map[transaction.Outpoint]int
	selectHook func(context.Context) error
	rows       map[transaction.Outpoint]struct{}
}

func (s *submitTLookup) OutputAdmittedByTopic(_ context.Context, p *engine.OutputAdmittedByTopic) error {
	if p.Topic != s.topic {
		return nil
	}
	_, _, id, err := transaction.ParseBeef(p.AtomicBEEF)
	if err != nil {
		return err
	}
	op := transaction.Outpoint{Txid: *id, Index: p.OutputIndex}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op == s.target {
		s.attempts++
		if s.failures != 0 {
			if s.failures > 0 {
				s.failures--
			}
			return submitTCallbackError
		}
	}
	s.rows[op] = struct{}{}
	return nil
}

func (s *submitTLookup) OutputSpent(ctx context.Context, p *engine.OutputSpent) error {
	if p.Topic == s.topic {
		s.mu.Lock()
		if s.spends == nil {
			s.spends = make(map[transaction.Outpoint]int)
		}
		s.spends[*p.Outpoint]++
		s.mu.Unlock()
	}
	return s.OutputNoLongerRetainedInHistory(ctx, p.Outpoint, p.Topic)
}
func (s *submitTLookup) OutputNoLongerRetainedInHistory(_ context.Context, op *transaction.Outpoint, topic string) error {
	if topic == s.topic {
		s.mu.Lock()
		delete(s.rows, *op)
		s.mu.Unlock()
	}
	return nil
}
func (s *submitTLookup) OutputEvicted(ctx context.Context, op *transaction.Outpoint) error {
	return s.OutputNoLongerRetainedInHistory(ctx, op, s.topic)
}
func (*submitTLookup) OutputBlockHeightUpdated(context.Context, *chainhash.Hash, uint32, uint64) error {
	return nil
}
func (*submitTLookup) GetDocumentation() string       { return "Test lookup" }
func (*submitTLookup) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

func (s *submitTLookup) formulas() []lookup.LookupFormula {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]lookup.LookupFormula, 0, len(s.rows))
	for op := range s.rows {
		rows = append(rows, lookup.LookupFormula{Outpoint: &op})
	}
	slices.SortFunc(rows, func(a, b lookup.LookupFormula) int {
		return strings.Compare(a.Outpoint.String(), b.Outpoint.String())
	})
	return rows
}

func (s *submitTLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: s.formulas()}, nil
}

func (s *submitTLookup) LookupAll(ctx context.Context, _ *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	rows := s.formulas()
	if s.selectHook != nil {
		if err := s.selectHook(ctx); err != nil {
			return nil, 0, false, err
		}
	}
	return rows, len(rows), true, nil
}

func (s *submitTLookup) setFailures(n int) {
	s.mu.Lock()
	s.failures = n
	s.mu.Unlock()
}

func (s *submitTLookup) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func submitTOutput(value uint64, opcode byte) *transaction.TransactionOutput {
	lock := script.Script{opcode}
	return &transaction.TransactionOutput{LockingScript: &lock, Satoshis: value}
}
