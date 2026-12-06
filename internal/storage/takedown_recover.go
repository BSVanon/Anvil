package storage

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// TakedownOpenAction is a revocation action the wallet holds whose BEEF is
// not recorded yet. Its reference is kept as soon as CreateAction returns, so
// a restart aborts that action by reference instead of building a second one
// against an advert output the wallet still reserves.
type TakedownOpenAction struct {
	Outpoint  string `json:"outpoint"`
	Reference string `json:"reference"`
}

// maxTakedownOpenActions bounds the references kept per object; one per
// advert output is the steady state.
const maxTakedownOpenActions = 16

// ErrRevocationAwaitingSweep reports an unsigned revocation action the wallet
// holds under a reference the node never kept (the process stopped between
// the wallet committing the action and the reference write). Only the
// wallet's abandoned-action sweep can fail it; the retry pass tries again.
var ErrRevocationAwaitingSweep = errors.New("an unsigned UHRP revocation awaits the wallet's abandoned-action sweep")

// AbandonedActionSweeper is offered by a wallet that can fail the unsigned
// actions it has held longer than its abandoned-action age, releasing their
// inputs. go-wallet-toolbox's storage provider does this (AbortAbandoned, the
// fail_abandoned monitor task).
type AbandonedActionSweeper interface {
	AbortAbandoned(ctx context.Context) error
}

func (s *Store) keepTakedownOpenAction(id, outpoint, reference string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	kept := false
	for i := range obj.TakedownOpenActions {
		if obj.TakedownOpenActions[i].Outpoint == outpoint {
			obj.TakedownOpenActions[i].Reference = reference
			kept = true
		}
	}
	if !kept {
		if len(obj.TakedownOpenActions) >= maxTakedownOpenActions {
			return errors.New("too many open UHRP revocation actions")
		}
		obj.TakedownOpenActions = append(obj.TakedownOpenActions, TakedownOpenAction{Outpoint: outpoint, Reference: reference})
	}
	return s.writeObject(obj)
}

func (s *Store) dropTakedownOpenAction(id, outpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	obj.TakedownOpenActions = withoutOpenAction(obj.TakedownOpenActions, outpoint)
	return s.writeObject(obj)
}

func withoutOpenAction(open []TakedownOpenAction, outpoint string) []TakedownOpenAction {
	kept := open[:0:0]
	for _, action := range open {
		if action.Outpoint != outpoint {
			kept = append(kept, action)
		}
	}
	return kept
}

// recoverRevocationActions leaves the wallet holding no revocation action for
// obj without a recorded BEEF: kept references are aborted, a signed action
// without a BEEF is aborted by txid, and an unsigned action with no kept
// reference is handed to the wallet's abandoned-action sweep. It reads the
// object as stored and returns it as stored afterwards.
func (s *Store) recoverRevocationActions(ctx context.Context, advertiser *Advertiser, id string) (Object, error) {
	obj, err := s.takedownObject(id)
	if err != nil {
		return obj, err
	}
	held := revocationOutpoints(obj.TakedownRevocations)
	heldTxids := revocationTxids(obj.TakedownRevocations)
	for _, open := range obj.TakedownOpenActions {
		if _, ok := held[open.Outpoint]; !ok {
			if err := advertiser.abortOpenRevocation(ctx, obj, open); err != nil {
				return obj, err
			}
		}
		if err := s.dropTakedownOpenAction(obj.ID, open.Outpoint); err != nil {
			return obj, err
		}
	}
	if err := advertiser.reconcileRevocationActions(ctx, obj, held, heldTxids); err != nil {
		return obj, err
	}
	return s.takedownObject(obj.ID)
}

// revocationTxids are the txids of the recorded revocations. A wallet lists
// the inputs of an action only once it knows the transaction, so a recorded
// revocation is recognized by its txid as well as by its spent outpoint.
func revocationTxids(revocations []TakedownRevocation) map[chainhash.Hash]struct{} {
	txids := make(map[chainhash.Hash]struct{}, len(revocations))
	for _, revocation := range revocations {
		if _, _, txid, err := atomicWalletBEEF(revocation.BEEF); err == nil && txid != nil {
			txids[*txid] = struct{}{}
		}
	}
	return txids
}

// abortOpenRevocation aborts the action held under the kept reference. A
// refusal is accepted when the wallet lists no live revocation action of obj
// spending that outpoint any more: it was already aborted, failed or sent.
func (a *Advertiser) abortOpenRevocation(ctx context.Context, obj Object, open TakedownOpenAction) error {
	aborted, err := a.wallet.AbortAction(ctx, wallet.AbortActionArgs{Reference: []byte(open.Reference)}, "")
	if err == nil && aborted != nil && aborted.Aborted {
		return nil
	}
	if err == nil {
		err = errors.New("abort returned no result")
	}
	actions, listErr := a.listRevocationActions(ctx, obj)
	if listErr != nil {
		return listErr
	}
	for _, action := range actions {
		if actionSpends(action, open.Outpoint) {
			return fmt.Errorf("abort open UHRP revocation: %w", err)
		}
	}
	return nil
}

func (a *Advertiser) listRevocationActions(ctx context.Context, obj Object) ([]wallet.Action, error) {
	include := true
	limit := uint32(wallet.MaxActionsLimit)
	result, err := a.wallet.ListActions(ctx, wallet.ListActionsArgs{
		Labels: revocationLabels(obj), LabelQueryMode: wallet.QueryModeAll,
		IncludeLabels: &include, IncludeInputs: &include, Limit: &limit,
	}, "")
	if err != nil {
		return nil, fmt.Errorf("list UHRP revocation actions: %w", err)
	}
	if result == nil {
		return nil, errors.New("list UHRP revocation actions returned no result")
	}
	return result.Actions, nil
}

func actionSpends(action wallet.Action, outpoint string) bool {
	for _, input := range action.Inputs {
		if input.SourceOutpoint.String() == outpoint {
			return true
		}
	}
	return false
}

func actionHeld(action wallet.Action, held map[string]struct{}, heldTxids map[chainhash.Hash]struct{}) bool {
	if _, ok := heldTxids[action.Txid]; ok && action.Txid != (chainhash.Hash{}) {
		return true
	}
	for _, input := range action.Inputs {
		if _, ok := held[input.SourceOutpoint.String()]; ok {
			return true
		}
	}
	return false
}

// reconcileRevocationActions aborts every live revocation action of obj that
// has no recorded BEEF. An unsigned action carries no txid in the wallet's
// listing and its reference was not kept, so only the wallet's sweep can
// fail it: the sweep runs once, and ErrRevocationAwaitingSweep is returned
// while the action is younger than the wallet's abandoned-action age.
func (a *Advertiser) reconcileRevocationActions(ctx context.Context, obj Object, held map[string]struct{}, heldTxids map[chainhash.Hash]struct{}) error {
	actions, err := a.listRevocationActions(ctx, obj)
	if err != nil {
		return err
	}
	unswept, err := a.abortLooseRevocations(ctx, actions, held, heldTxids)
	if err != nil || !unswept {
		return err
	}
	sweeper, ok := a.wallet.(AbandonedActionSweeper)
	if !ok {
		return fmt.Errorf("%w: the wallet offers no sweep", ErrRevocationAwaitingSweep)
	}
	if err := sweeper.AbortAbandoned(ctx); err != nil {
		return fmt.Errorf("sweep abandoned wallet actions: %w", err)
	}
	if actions, err = a.listRevocationActions(ctx, obj); err != nil {
		return err
	}
	if unswept, err = a.abortLooseRevocations(ctx, actions, held, heldTxids); err != nil {
		return err
	}
	if unswept {
		return ErrRevocationAwaitingSweep
	}
	return nil
}

// abortLooseRevocations aborts the listed actions without a held input that
// have a txid. unswept reports an unsigned action without one.
func (a *Advertiser) abortLooseRevocations(ctx context.Context, actions []wallet.Action, held map[string]struct{}, heldTxids map[chainhash.Hash]struct{}) (unswept bool, err error) {
	for _, action := range actions {
		if actionHeld(action, held, heldTxids) {
			continue
		}
		switch action.Status {
		case wallet.ActionStatusUnsigned, wallet.ActionStatusNoSend, wallet.ActionStatusUnprocessed, wallet.ActionStatusNonFinal, wallet.ActionStatus("unfail"):
			if action.Txid == (chainhash.Hash{}) {
				unswept = true
				continue
			}
			aborted, err := a.wallet.AbortAction(ctx, wallet.AbortActionArgs{Reference: []byte(action.Txid.String())}, "")
			if err != nil {
				return false, fmt.Errorf("abort incomplete UHRP revocation: %w", err)
			}
			if aborted == nil || !aborted.Aborted {
				return false, errors.New("abort incomplete UHRP revocation returned no result")
			}
		default:
			return false, fmt.Errorf("UHRP revocation action %s has no durable BEEF", action.Status)
		}
	}
	return unswept, nil
}
