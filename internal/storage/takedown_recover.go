package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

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
// the wallet committing the action and the reference write) that is still
// younger than takedownAbortMinAge. The retry pass tries again once it is old
// enough.
var ErrRevocationAwaitingSweep = errors.New("an unsigned UHRP revocation awaits the node's abort of its own unsigned actions")

// takedownAbortMinAge keeps the node's abort off a revocation action in
// flight: only an unsigned action older than this is failed.
const takedownAbortMinAge = 5 * time.Minute

// NodeActionAborter is offered by a wallet that can fail the node's own
// unsigned actions by label and age (wallet.NodeWallet). It aborts only an
// action that carries the node label and every extra label given, so a
// caller that passes one object's revocation labels never touches an
// operator's action or another object's revocation.
type NodeActionAborter interface {
	AbortNodeUnsignedActions(ctx context.Context, minAge time.Duration, extraLabels ...string) (int, error)
}

// errTooManyOpenActions refuses a revocation action the object has no room
// to keep a reference for.
var errTooManyOpenActions = errors.New("too many open UHRP revocation actions")

// checkTakedownOpenRoom refuses, before the wallet creates an action, an
// object whose kept references are at the cap and that holds none for
// outpoint, so no action is created that could not be kept. The caller holds
// the object's advert lock, so keepTakedownOpenAction's own check, kept as
// the guard of last resort, cannot fail after this one passes.
func (s *Store) checkTakedownOpenRoom(id, outpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	if !openActionHasRoom(obj.TakedownOpenActions, outpoint) {
		return errTooManyOpenActions
	}
	return nil
}

func openActionHasRoom(open []TakedownOpenAction, outpoint string) bool {
	for _, action := range open {
		if action.Outpoint == outpoint {
			return true
		}
	}
	return len(open) < maxTakedownOpenActions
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
		// Checked before CreateAction by checkTakedownOpenRoom; a refusal
		// here would leave the action to the sweep, so it cannot happen
		// while the advert lock is held.
		if !openActionHasRoom(obj.TakedownOpenActions, outpoint) {
			return errTooManyOpenActions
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
// reference is aborted by the node's label-and-age abort. It reads the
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
//
// Known delay, not a loss: the wallet lists no inputs for an unsigned action,
// so a refused abort of a still-unsigned action reads as gone here. The
// action is not forgotten: the reconcileRevocationActions pass that follows
// in recoverRevocationActions lists the object's revocation actions by label,
// finds an unsigned one with no txid and fails it with the label-and-age
// abort once it is older than takedownAbortMinAge (ErrRevocationAwaitingSweep
// until then, and the retry pass tries again). Until then its advert output
// stays reserved by the wallet; nothing is spent twice. Retrying the
// reference instead could not tell a stuck abort from an action that is
// already gone, and would hold the takedown on it.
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
// listing and its reference was not kept, so only the label-and-age abort can
// fail it: the abort runs once, with this object's revocation labels and
// takedownAbortMinAge, and ErrRevocationAwaitingSweep is returned while the
// action is younger than that age.
func (a *Advertiser) reconcileRevocationActions(ctx context.Context, obj Object, held map[string]struct{}, heldTxids map[chainhash.Hash]struct{}) error {
	actions, err := a.listRevocationActions(ctx, obj)
	if err != nil {
		return err
	}
	unswept, err := a.abortLooseRevocations(ctx, actions, held, heldTxids)
	if err != nil || !unswept {
		return err
	}
	aborter, ok := a.wallet.(NodeActionAborter)
	if !ok {
		return fmt.Errorf("%w: the wallet offers no abort of the node's unsigned actions", ErrRevocationAwaitingSweep)
	}
	if _, err := aborter.AbortNodeUnsignedActions(ctx, takedownAbortMinAge, revocationLabels(obj)...); err != nil {
		return fmt.Errorf("abort the node's unsigned wallet actions: %w", err)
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
