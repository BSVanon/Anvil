package api

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func (w *storageActionWallet) CreateAction(ctx context.Context, args sdkwallet.CreateActionArgs, _ string) (*sdkwallet.CreateActionResult, error) {
	w.createCalls.Add(1)
	if w.failCreate.Load() {
		return nil, errors.New("wallet action refused")
	}
	if w.failCreateOnce.Swap(false) {
		return nil, errors.New("wallet action refused once")
	}
	if len(args.Outputs) > 1 {
		return nil, errors.New("test wallet expects at most one output")
	}
	if len(args.Inputs) == 0 && len(args.Outputs) == 0 && args.Options != nil && len(args.Options.SendWith) > 0 {
		w.sendWithCalls.Add(1)
		w.mu.Lock()
		defer w.mu.Unlock()
		result := &sdkwallet.CreateActionResult{}
		for _, txid := range args.Options.SendWith {
			key := txid.String()
			action := w.actions[key]
			if action == nil {
				return nil, errors.New("sendWith action is missing")
			}
			if action.action.Status == sdkwallet.ActionStatusNoSend {
				action.action.Status = sdkwallet.ActionStatusUnproven
				w.networkCalls.Add(1)
			}
			result.SendWithResults = append(result.SendWithResults, sdkwallet.SendWithResult{Txid: txid, Status: sdkwallet.ActionResultStatusUnproven})
		}
		return result, nil
	}
	if len(args.Inputs) == 0 {
		if len(args.Outputs) != 1 {
			return nil, errors.New("test wallet expects an output for a mint")
		}
		if gate := w.mintGate.Load(); gate != nil {
			if err := (*gate)(ctx); err != nil {
				return nil, err
			}
		}
		locking := script.NewFromBytes(args.Outputs[0].LockingScript)
		output := &transaction.TransactionOutput{LockingScript: locking, Satoshis: args.Outputs[0].Satoshis}
		tx := overlaytest.SpendingTx(w.t, output)
		body, err := testTransactionBEEF(tx)
		if err != nil {
			return nil, err
		}
		w.mu.Lock()
		w.storeOutputLocked(args.Outputs[0], tx, body)
		w.mu.Unlock()
		w.networkCalls.Add(1)
		if w.dropCreateResult.Swap(false) {
			return nil, nil
		}
		if w.failAfterCreate.Swap(false) {
			return nil, errors.New("wallet failed to build the action result")
		}
		if w.malformedCreateResult.Load() {
			return &sdkwallet.CreateActionResult{Tx: []byte{0x01}}, nil
		}
		return &sdkwallet.CreateActionResult{Tx: body, Txid: *tx.TxID()}, nil
	}
	inputs, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		txid := input.Outpoint.Txid
		tx.AddInput(&transaction.TransactionInput{
			SourceTXID: &txid, SourceTxOutIndex: input.Outpoint.Index,
			SourceTransaction: inputs.FindTransactionByHash(&txid),
			SequenceNumber:    transaction.DefaultSequenceNumber,
		})
	}
	var actionOutput *sdkwallet.CreateActionOutput
	if len(args.Outputs) == 1 {
		locking := script.NewFromBytes(args.Outputs[0].LockingScript)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking, Satoshis: args.Outputs[0].Satoshis})
		output := args.Outputs[0]
		actionOutput = &output
	} else {
		payout := script.Script{script.OpTRUE}
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &payout})
	}
	body, err := testTransactionBEEF(tx)
	if err != nil {
		return nil, err
	}
	reference := []byte("storage-action-" + tx.TxID().String())
	actionInputs := make([]sdkwallet.ActionInput, 0, len(args.Inputs))
	for _, input := range args.Inputs {
		actionInputs = append(actionInputs, sdkwallet.ActionInput{SourceOutpoint: input.Outpoint})
	}
	key := tx.TxID().String()
	w.mu.Lock()
	if w.actions == nil {
		w.actions = make(map[string]*storageWalletAction)
	}
	// An unsigned action is listed without a txid, as go-wallet-toolbox lists it.
	w.actions[key] = &storageWalletAction{action: sdkwallet.Action{
		Status:      sdkwallet.ActionStatusUnsigned,
		Description: args.Description, Labels: append([]string(nil), args.Labels...), Inputs: actionInputs,
	}, reference: append([]byte(nil), reference...)}
	w.pending = &storagePendingAction{
		tx: tx, output: actionOutput, key: key, reference: reference,
		labels: append([]string(nil), args.Labels...), inputs: actionInputs,
	}
	if len(args.Outputs) == 0 && storageTagsMatch(args.Labels, []string{"uhrp revocation"}, sdkwallet.QueryModeAll) {
		w.lastRevocationLabels = append([]string(nil), args.Labels...)
		w.revocationCreateNoSend.Store(args.Options != nil && args.Options.NoSend != nil && *args.Options.NoSend)
	}
	w.mu.Unlock()
	if w.dropCreateResult.Swap(false) {
		return nil, nil
	}
	return &sdkwallet.CreateActionResult{SignableTransaction: &sdkwallet.SignableTransaction{
		Tx: body, Reference: reference,
	}}, nil
}

func (w *storageActionWallet) SignAction(_ context.Context, args sdkwallet.SignActionArgs, _ string) (*sdkwallet.SignActionResult, error) {
	w.signCalls.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		return nil, errors.New("no pending storage action")
	}
	if storageTagsMatch(w.pending.labels, []string{"uhrp revocation"}, sdkwallet.QueryModeAll) {
		w.revocationSignNoSend.Store(args.Options != nil && args.Options.NoSend != nil && *args.Options.NoSend)
	}
	for index, spend := range args.Spends {
		if int(index) >= len(w.pending.tx.Inputs) {
			return nil, errors.New("storage action input is missing")
		}
		unlocking := script.Script(spend.UnlockingScript)
		w.pending.tx.Inputs[index].UnlockingScript = &unlocking
	}
	body, err := testTransactionBEEF(w.pending.tx)
	if err != nil {
		return nil, err
	}
	removed := make(map[string]storageWalletOutput)
	for _, input := range w.pending.tx.Inputs {
		if input.SourceTXID != nil {
			key := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}.String()
			if output, ok := w.outputs[key]; ok {
				removed[key] = output
				delete(w.outputs, key)
			}
		}
	}
	txid := *w.pending.tx.TxID()
	if w.pending.output != nil {
		w.storeOutputLocked(*w.pending.output, w.pending.tx, body)
	}
	delete(w.actions, w.pending.key)
	status := sdkwallet.ActionStatusUnproven
	if args.Options != nil && args.Options.NoSend != nil && *args.Options.NoSend {
		status = sdkwallet.ActionStatusNoSend
	} else {
		w.networkCalls.Add(1)
	}
	if w.actions == nil {
		w.actions = make(map[string]*storageWalletAction)
	}
	w.actions[txid.String()] = &storageWalletAction{action: sdkwallet.Action{
		Txid: txid, Status: status, Description: "storage action",
		Labels: append([]string(nil), w.pending.labels...), Inputs: append([]sdkwallet.ActionInput(nil), w.pending.inputs...),
	}, reference: append([]byte(nil), w.pending.reference...), removed: removed}
	w.pending = nil
	if w.dropSignResult.Swap(false) {
		if w.failListAfterSign.Load() {
			w.failNextList.Store(true)
		}
		return nil, nil
	}
	return &sdkwallet.SignActionResult{Tx: body, Txid: txid}, nil
}

func (w *storageActionWallet) ListActions(_ context.Context, args sdkwallet.ListActionsArgs, _ string) (*sdkwallet.ListActionsResult, error) {
	w.listActionCalls.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	result := &sdkwallet.ListActionsResult{}
	for _, stored := range w.actions {
		if !storageTagsMatch(stored.action.Labels, args.Labels, args.LabelQueryMode) {
			continue
		}
		action := stored.action
		if args.IncludeLabels == nil || !*args.IncludeLabels {
			action.Labels = nil
		}
		if args.IncludeInputs == nil || !*args.IncludeInputs {
			action.Inputs = nil
		}
		result.Actions = append(result.Actions, action)
		result.TotalActions++
	}
	return result, nil
}

func (w *storageActionWallet) AbortAction(_ context.Context, args sdkwallet.AbortActionArgs, _ string) (*sdkwallet.AbortActionResult, error) {
	w.abortCalls.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	want := string(args.Reference)
	for key, stored := range w.actions {
		if key != want && string(stored.reference) != want {
			continue
		}
		for outpoint, output := range stored.removed {
			w.outputs[outpoint] = output
		}
		delete(w.actions, key)
		if w.pending != nil && (w.pending.key == key || string(w.pending.reference) == want) {
			w.pending = nil
		}
		return &sdkwallet.AbortActionResult{Aborted: true}, nil
	}
	return nil, errors.New("storage action to abort is missing")
}

// AbortNodeUnsignedActions fails every unsigned action that carries the node
// label and every extra label, as the node wallet's runtime abort does for an
// action older than minAge (the fake keeps no creation time, so every
// matching action counts as old).
func (w *storageActionWallet) AbortNodeUnsignedActions(_ context.Context, _ time.Duration, extraLabels ...string) (int, error) {
	w.abortNodeCalls.Add(1)
	labels := append([]string{nodeaction.Label}, extraLabels...)
	w.mu.Lock()
	defer w.mu.Unlock()
	aborted := 0
	for key, stored := range w.actions {
		if stored.action.Status != sdkwallet.ActionStatusUnsigned || !storageTagsMatch(stored.action.Labels, labels, sdkwallet.QueryModeAll) {
			continue
		}
		w.abortCalls.Add(1)
		aborted++
		for outpoint, output := range stored.removed {
			w.outputs[outpoint] = output
		}
		delete(w.actions, key)
		if w.pending != nil && w.pending.key == key {
			w.pending = nil
		}
	}
	return aborted, nil
}

func (w *storageActionWallet) ListOutputs(ctx context.Context, args sdkwallet.ListOutputsArgs, originator string) (*sdkwallet.ListOutputsResult, error) {
	w.listCalls.Add(1)
	if w.failNextList.Swap(false) {
		return nil, errors.New("wallet list result dropped")
	}
	if args.Basket != "uhrp advertisements" {
		return w.Interface.ListOutputs(ctx, args, originator)
	}
	w.mu.Lock()
	result := &sdkwallet.ListOutputsResult{}
	for _, stored := range w.outputs {
		if stored.basket != args.Basket || !storageTagsMatch(stored.output.Tags, args.Tags, args.TagQueryMode) {
			continue
		}
		output := stored.output
		if args.IncludeTags == nil || !*args.IncludeTags {
			output.Tags = nil
		}
		result.Outputs = append(result.Outputs, output)
		result.TotalOutputs++
		if args.Include == sdkwallet.OutputIncludeEntireTransactions {
			// One BEEF holds every listed transaction, as the wallet's does.
			merged := transaction.NewBeefV2()
			if len(result.BEEF) != 0 {
				_ = merged.MergeBeefBytes(result.BEEF)
			}
			_ = merged.MergeBeefBytes(stored.beef)
			if body, err := merged.Bytes(); err == nil {
				result.BEEF = body
			}
		}
	}
	w.mu.Unlock()
	if override := w.listOverride.Load(); override != nil {
		return (*override)(ctx, result)
	}
	return result, nil
}

func (w *storageActionWallet) storeOutputLocked(action sdkwallet.CreateActionOutput, tx *transaction.Transaction, beef []byte) {
	if w.outputs == nil {
		w.outputs = make(map[string]storageWalletOutput)
	}
	index := 0
	for i, output := range tx.Outputs {
		if output.LockingScript != nil && bytes.Equal(output.LockingScript.Bytes(), action.LockingScript) {
			index = i
			break
		}
	}
	outpoint := transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(index)} // #nosec G115 -- transaction output indexes fit uint32.
	w.outputs[outpoint.String()] = storageWalletOutput{
		basket: action.Basket,
		beef:   append([]byte(nil), beef...),
		output: sdkwallet.Output{
			Satoshis: action.Satoshis, LockingScript: append([]byte(nil), action.LockingScript...),
			Spendable: true, Tags: append([]string(nil), action.Tags...), Outpoint: outpoint,
		},
	}
}

func storageTagsMatch(have, want []string, mode sdkwallet.QueryMode) bool {
	if len(want) == 0 {
		return true
	}
	matches := 0
	for _, query := range want {
		for _, tag := range have {
			if tag == query {
				matches++
				break
			}
		}
	}
	if mode == sdkwallet.QueryModeAny {
		return matches > 0
	}
	return matches == len(want)
}

// InternalizeAction accepts a BRC-105 payment and records the satoshis of
// its payment output, so a test can prove what a customer was charged.
func (w *storageActionWallet) InternalizeAction(_ context.Context, args sdkwallet.InternalizeActionArgs, _ string) (*sdkwallet.InternalizeActionResult, error) {
	_, tx, _, err := atomicBEEFTransaction(args.Tx)
	if err != nil || len(args.Outputs) != 1 || int(args.Outputs[0].OutputIndex) >= len(tx.Outputs) {
		return nil, errors.New("test wallet expects one atomic BEEF payment output")
	}
	w.mu.Lock()
	w.internalizedSats = append(w.internalizedSats, tx.Outputs[args.Outputs[0].OutputIndex].Satoshis)
	hook := w.afterInternalize
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
	return &sdkwallet.InternalizeActionResult{Accepted: true}, nil
}

// internalized is a copy of every payment the node wallet accepted.
func (w *storageActionWallet) internalized() []uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]uint64(nil), w.internalizedSats...)
}

// atomicBEEFTransaction parses an atomic BEEF into its subject transaction.
func atomicBEEFTransaction(raw []byte) (*transaction.Beef, *transaction.Transaction, *chainhash.Hash, error) {
	beef, txid, err := transaction.NewBeefFromAtomicBytes(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	tx := beef.FindTransaction(txid.String())
	if tx == nil {
		return nil, nil, nil, errors.New("atomic BEEF lacks its subject")
	}
	return beef, tx, txid, nil
}
