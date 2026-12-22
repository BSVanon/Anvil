package wallet

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	wtkerrors "github.com/bsv-blockchain/go-wallet-toolbox/pkg/errors"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type noSendState struct {
	action       wdk.TxStatus
	request      wdk.ProvenTxReqStatus
	inputFree    bool
	changeUTXO   wdk.UTXOStatus
	balance      string // "change", "funding", or empty for zero
	failedChange bool   // The row stays marked spendable, but listOutputs excludes it.
}

var (
	noSendParked = noSendState{action: wdk.TxStatusNoSend, request: wdk.ProvenTxStatusNoSend, balance: "change"}
	noSendSent   = noSendState{
		action: wdk.TxStatusUnproven, request: wdk.ProvenTxStatusUnmined,
		changeUTXO: wdk.UTXOStatusUnproven, balance: "change",
	}
	noSendMined = noSendState{
		action: wdk.TxStatusCompleted, request: wdk.ProvenTxStatusCompleted,
		changeUTXO: wdk.UTXOStatusMined, balance: "change",
	}
)

func (f *noSendLifecycle) requireState(t *testing.T, want noSendState) {
	t.Helper()
	listed := f.requireActionChange(t, want)
	input := f.changes(t, f.funding)[0]
	f.requireInput(t, input, want.inputFree)
	if want.balance == "funding" {
		listed[fmt.Sprintf("%s.%d", f.funding, input.Vout)] = storageTestFunding
	}
	f.requireListed(t, listed)
}

func (f *noSendLifecycle) sendWith() (*sdk.CreateActionResult, error) {
	synchronous := false
	return f.wallet.inner.CreateAction(f.ctx, sdk.CreateActionArgs{
		Description: "Retire externally submitted advert",
		Options: &sdk.CreateActionOptions{
			SendWith: []chainhash.Hash{f.signed.Txid}, AcceptDelayedBroadcast: &synchronous,
		},
	}, "anvil")
}

func prepareExternalNoSend(t *testing.T, restart bool) *noSendLifecycle {
	t.Helper()
	f := newNoSendLifecycle(t)
	f.build(t)
	f.requireState(t, noSendParked)
	f.requireFunding(t, false, "")
	if err := f.network.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if restart {
		f.wallet.Close()
		f.open(t)
		f.requireState(t, noSendParked)
		f.requirePosts(t, 0)
	}
	return f
}

func TestNoSendLifecycleSendWith(t *testing.T) {
	tests := []struct {
		name   string
		post   noSendPostAnswer
		status wdk.ResultStatusForTxID
		want   noSendState
		result wdk.SendWithResultStatus
		retry  bool
	}{
		{"accepted", noSendAccepted, wdk.ResultStatusForTxIDKnown, noSendSent, wdk.SendWithResultStatusUnproven, false},
		{"already-known", noSendAlreadyKnown, wdk.ResultStatusForTxIDKnown, noSendSent, wdk.SendWithResultStatusUnproven, false},
		{"double-spend-seen", noSendDoubleSpend, wdk.ResultStatusForTxIDKnown, noSendSent, wdk.SendWithResultStatusUnproven, false},
		{"double-spend-status-miss", noSendDoubleSpend, wdk.ResultStatusForTxIDNotFound,
			noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusDoubleSpend}, wdk.SendWithResultStatusFailed, false},
		{"plain-refusal", noSendRefused, wdk.ResultStatusForTxIDKnown,
			noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusInvalid}, wdk.SendWithResultStatusFailed, false},
		{"per-transaction-timeout", noSendTimeout, wdk.ResultStatusForTxIDKnown,
			noSendState{action: wdk.TxStatusSending, request: wdk.ProvenTxStatusSending, balance: "change"}, wdk.SendWithResultStatusSending, true},
		{"top-level-timeout", noSendPostError, wdk.ResultStatusForTxIDKnown,
			noSendState{action: wdk.TxStatusNoSend, request: wdk.ProvenTxStatusSending, balance: "change"}, "", true},
	}
	for _, mode := range []string{"open", "restart"} {
		t.Run(mode, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					f := prepareExternalNoSend(t, mode == "restart")
					f.network.script([]noSendPostAnswer{tt.post}, tt.status)
					result, err := f.sendWith()
					t.Logf("sendWith result=%+v error=%v", result, err)
					switch {
					case tt.result == wdk.SendWithResultStatusUnproven:
						if err != nil || result == nil || len(result.SendWithResults) != 1 ||
							result.SendWithResults[0].Txid != f.signed.Txid ||
							result.SendWithResults[0].Status != sdk.ActionResultStatusUnproven {
							t.Fatalf("expected unproven sendWith result for %s", f.signed.Txid.String())
						}
					case tt.result == "":
						if result != nil || !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("expected a top-level deadline error, got %v", err)
						}
					default:
						var review *wtkerrors.ProcessActionError
						if result != nil || !errors.As(err, &review) || len(review.SendWithResults) != 1 ||
							review.SendWithResults[0].Status != tt.result || string(review.SendWithResults[0].TxID) != f.signed.Txid.String() {
							t.Fatalf("expected a sendWith review error with status %s, got %v", tt.result, err)
						}
					}
					f.requirePosts(t, 1)
					f.requireState(t, tt.want)
					f.requireFunding(t, tt.want.changeUTXO == wdk.UTXOStatusUnproven, f.signed.Txid.String())
					postCount := 1
					afterTick := tt.want
					if tt.retry {
						f.network.script([]noSendPostAnswer{noSendAlreadyKnown}, wdk.ResultStatusForTxIDKnown)
						postCount++
						afterTick = noSendSent
					}
					f.tick(t, true)
					f.requirePosts(t, postCount)
					f.requireState(t, afterTick)
					f.network.mine(t, &f.signed.Txid)
					f.tick(t, true)
					if tt.want.action != wdk.TxStatusFailed {
						afterTick = noSendMined
					}
					f.requireState(t, afterTick)
					f.tick(t, true)
					f.requireState(t, afterTick)
					f.requirePosts(t, postCount)
					if tt.post == noSendRefused {
						// A proof alone did nothing. Request recovery explicitly, then
						// run unfail and check-for-proofs on successive ticks.
						list, err := f.wallet.inner.ListFailedActions(f.ctx, sdk.ListActionsArgs{}, true, "anvil")
						if err != nil || list == nil || len(list.Actions) != 1 || list.Actions[0].Txid != f.signed.Txid {
							t.Fatalf("request unfail: actions=%+v error=%v", list, err)
						}
						f.requireState(t, noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusUnfail})
						f.tick(t, true)
						f.requireState(t, noSendSent)
						f.tick(t, true)
						f.requireState(t, noSendMined)
						f.requirePosts(t, postCount)
					}
				})
			}
		})
	}
}

func TestNoSendLifecycleInternalize(t *testing.T) {
	for _, mode := range []string{"open", "restart"} {
		t.Run(mode, func(t *testing.T) {
			f := prepareExternalNoSend(t, mode == "restart")
			change := f.changes(t, f.signed.Txid.String())[0]
			f.internalizeChange(t, f.signed.Tx, change)
			f.requireState(t, noSendParked)
			if got := f.changes(t, f.signed.Txid.String())[0]; got.ID != change.ID {
				t.Fatalf("internalize replaced the change row %d with %d", change.ID, got.ID)
			}
			f.tick(t, true)
			f.requireState(t, noSendParked)
			f.network.mine(t, &f.signed.Txid)
			f.tick(t, true)
			f.requireState(t, noSendMined)
			f.requireFunding(t, true, f.signed.Txid.String())
			f.requirePosts(t, 0)
		})
	}
}

func TestNoSendLifecycleAbortAfterBroadcast(t *testing.T) {
	f := prepareExternalNoSend(t, false)
	result, err := f.wallet.inner.AbortAction(f.ctx, sdk.AbortActionArgs{Reference: f.ref}, "anvil")
	if err != nil || result == nil || !result.Aborted {
		t.Fatalf("abort result=%+v error=%v", result, err)
	}
	want := noSendState{
		action: wdk.TxStatusAborted, request: wdk.ProvenTxStatusInvalid,
		inputFree: true, balance: "funding",
	}
	f.requireState(t, want)
	f.requireFunding(t, true, f.funding)
	want.action = wdk.TxStatusFailed // the terminal review cascades invalid to the user action
	f.network.mine(t, &f.signed.Txid)
	for range 3 {
		f.tick(t, true)
		f.requireState(t, want)
	}
	f.requirePosts(t, 0)
}

func TestNoSendLifecycleMonitorDoesNotPostParked(t *testing.T) {
	for _, externallyAccepted := range []bool{false, true} {
		name := "network-absent"
		if externallyAccepted {
			name = "externally-accepted"
		}
		t.Run(name, func(t *testing.T) {
			f := newNoSendLifecycle(t)
			f.build(t)
			if externallyAccepted {
				if err := f.network.broadcast(f.raw.Bytes()); err != nil {
					t.Fatal(err)
				}
			}
			// Age the row past fail-abandoned's cutoff without changing its status.
			aged := time.Now().AddDate(-1, 0, 0)
			db := f.wallet.provider.Database.DB.WithContext(f.ctx)
			update := db.Table(db.NamingStrategy.TableName("Transaction")).Where("tx_id = ?", f.signed.Txid.String()).
				UpdateColumns(map[string]any{"created_at": aged, "updated_at": aged})
			if update.Error != nil || update.RowsAffected != 1 {
				t.Fatalf("age noSend row: rows=%d error=%v", update.RowsAffected, update.Error)
			}
			// Each cycle runs every monitor task, ages past the send-waiting
			// cutoff, makes the 24h noSend review due, and gives it a new tip.
			// Run beyond the default proof-attempt threshold across a restart.
			attemptLimit := defs.DefaultSynchronizeTxStatuses().MaxAttempts
			for tick := uint64(0); tick <= attemptLimit+1; tick++ {
				if tick == 1 {
					f.wallet.Close()
					f.open(t)
				}
				f.tick(t, true)
				f.requirePosts(t, 0)
			}
			want := noSendParked
			if !externallyAccepted {
				want = noSendState{action: wdk.TxStatusFailed, request: wdk.ProvenTxStatusInvalid}
			}
			f.requireState(t, want)
			known := f.known(t, f.signed.Txid.String())
			if !externallyAccepted && known.Attempts != attemptLimit {
				t.Fatalf("proof checks stopped after %d attempts, expected %d", known.Attempts, attemptLimit)
			}
			f.wallet.Close() // drain the toolbox's own background workers too
			f.requirePosts(t, 0)
			if known.WasBroadcast || known.RebroadcastAttempts != 0 {
				t.Fatalf("parked transaction entered the broadcast queue: %+v", known)
			}
		})
	}
}

// Balance and listOutputs also report parked or sending change. A separate
// unsigned CreateAction proves whether the allocator can actually use it.
func (f *noSendLifecycle) requireFunding(t *testing.T, available bool, txid string) {
	t.Helper()
	delayed, sign := false, false
	result, err := f.wallet.inner.CreateAction(f.ctx, sdk.CreateActionArgs{
		Description: "Probe default basket funding",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: []byte{0, 106, 1, 99}, Satoshis: 1, OutputDescription: "funding probe",
		}},
		Options: &sdk.CreateActionOptions{SignAndProcess: &sign, AcceptDelayedBroadcast: &delayed},
	}, "anvil")
	if !available {
		if !errors.Is(err, wdk.ErrNotEnoughFunds) {
			t.Fatalf("expected insufficient funds: result=%+v error=%v", result, err)
		}
		return
	}
	if err != nil || result == nil || result.SignableTransaction == nil {
		t.Fatalf("funding probe: result=%+v error=%v", result, err)
	}
	_, tx, _, err := transaction.ParseBeef(result.SignableTransaction.Tx)
	if err != nil || tx == nil || len(tx.Inputs) == 0 {
		t.Fatalf("parse funded action: %v", err)
	}
	for _, input := range tx.Inputs {
		if input.SourceTXID.String() != txid {
			t.Fatalf("funding probe selected %s instead of %s", input.SourceTXID.String(), txid)
		}
	}
	aborted, err := f.wallet.inner.AbortAction(f.ctx, sdk.AbortActionArgs{Reference: result.SignableTransaction.Reference}, "anvil")
	if err != nil || aborted == nil || !aborted.Aborted {
		t.Fatalf("release unsigned funding probe: result=%+v error=%v", aborted, err)
	}
}

func (f *noSendLifecycle) internalizeChangeArgs(t *testing.T, beef []byte, change *entity.Output) sdk.InternalizeActionArgs {
	t.Helper()
	prefix, err := base64.StdEncoding.DecodeString(*change.DerivationPrefix)
	if err != nil {
		t.Fatal(err)
	}
	suffix, err := base64.StdEncoding.DecodeString(*change.DerivationSuffix)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	return sdk.InternalizeActionArgs{
		Tx: beef, Description: "Import externally submitted advert",
		Outputs: []sdk.InternalizeOutput{{
			OutputIndex: change.Vout, Protocol: sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: key.PubKey(),
			},
		}},
	}
}

func (f *noSendLifecycle) internalizeChange(t *testing.T, beef []byte, change *entity.Output) {
	t.Helper()
	result, err := f.wallet.inner.InternalizeAction(f.ctx, f.internalizeChangeArgs(t, beef, change), "anvil")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("internalize result=%+v error=%v", result, err)
	}
}
