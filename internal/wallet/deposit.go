package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	depositLabel       = "anvil-deposit"
	depositDescription = "Operator wallet deposit"
)

type DepositError string

func (e DepositError) Error() string { return string(e) }

const (
	DepositInvalid     DepositError = "ERR_DEPOSIT_INVALID"
	DepositTooLarge    DepositError = "ERR_DEPOSIT_TOO_LARGE"
	DepositNotPayment  DepositError = "ERR_DEPOSIT_NOT_PAYMENT"
	DepositNotToNode   DepositError = "ERR_DEPOSIT_NOT_TO_NODE"
	DepositSPVInvalid  DepositError = "ERR_DEPOSIT_SPV_INVALID"
	DepositRejected    DepositError = "ERR_DEPOSIT_REJECTED"
	DepositUnavailable DepositError = "ERR_DEPOSIT_UNAVAILABLE"
	DepositConflict    DepositError = "ERR_DEPOSIT_CONFLICT"
)

type DepositResult struct {
	TxID           string `json:"txid"`
	Satoshis       uint64 `json:"satoshis"`
	DefaultBalance uint64 `json:"default_balance"`
}

// DepositBroadcaster is the network-facing walk used by POST /broadcast.
type DepositBroadcaster interface {
	BroadcastToARCTxContextWithOptions(context.Context, *transaction.Transaction, txrelay.SubmitOptions) (*txrelay.BroadcastResult, error)
}

// Deposit receives wallet payments under BRC-100 internalizeAction.
func (nw *NodeWallet) Deposit(ctx context.Context, args sdk.InternalizeActionArgs, broadcaster DepositBroadcaster) (*DepositResult, error) {
	payments, err := depositPayments(args.Outputs)
	if err != nil {
		return nil, err
	}
	parsed, err := beefnorm.Parse(args.Tx)
	if err != nil {
		// Record malformed BEEF in the shared validator's diagnostics.
		_, _, _ = nw.validateInternalizeBEEF(ctx, args.Tx)
		return nil, DepositSPVInvalid
	}
	if parsed.Format != transaction.ATOMIC_BEEF {
		return nil, DepositInvalid
	}
	tx := parsed.Tx
	for index := range payments {
		if uint64(index) >= uint64(len(tx.Outputs)) {
			return nil, DepositInvalid
		}
	}

	// Keep concurrent deposits to one walk. Legacy internalization can proceed
	// during the walk, so check the wallet and record again before writing.
	nw.depositMu.Lock()
	defer nw.depositMu.Unlock()
	txid, digest := parsed.Subject.String(), depositDigest(payments)
	nw.internalizeMu.Lock()
	_, replay, err := nw.checkDeposit(ctx, tx, txid, digest, payments)
	nw.internalizeMu.Unlock()
	if err != nil || replay != nil {
		return replay, err
	}

	satoshis, err := validateDepositScripts(ctx, nw.inner, tx, payments)
	if err != nil {
		return nil, err
	}
	checked, valid, err := nw.validateInternalizeBEEF(ctx, args.Tx)
	if err != nil {
		return nil, DepositUnavailable
	}
	if !valid {
		return nil, DepositSPVInvalid
	}
	if err := broadcastDeposit(ctx, broadcaster, tx, txid); err != nil {
		return nil, err
	}
	// Once the network accepts, finish recording even if the HTTP client
	// disconnects. The coordinator makes the toolbox's own post monotonic.
	nw.services.broadcasts.recordAccepted(txid)
	nw.internalizeMu.Lock()
	defer nw.internalizeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	records, replay, err := nw.checkDeposit(ctx, tx, txid, digest, payments)
	if err != nil || replay != nil {
		return replay, err
	}

	args.Tx = checked.BEEF
	args.Description = depositDescription
	args.Labels = []string{depositLabel}
	args.SeekPermission = nil
	accepted, err := nw.inner.InternalizeAction(ctx, args, "anvil")
	if err != nil || accepted == nil || !accepted.Accepted {
		return nil, DepositUnavailable
	}
	if _, err := nw.depositWalletCredit(ctx, tx, txid, payments); err != nil {
		return nil, DepositUnavailable
	}
	// A crash between the wallet commit and the record rename gives 409 on
	// retry by design. Repeating internalization would be unsafe.
	if err := records.save(nw.depositPath, txid, depositRecord{
		Digest: digest, Outcome: depositAccepted, Satoshis: &satoshis, RecordedAt: time.Now().UTC(),
	}); err != nil {
		return nil, DepositUnavailable
	}
	return nw.depositResult(ctx, txid, satoshis)
}

// checkDeposit runs under internalizeMu. A nil replay with no error means
// every selected outpoint is absent and the caller can continue a fresh deposit.
func (nw *NodeWallet) checkDeposit(ctx context.Context, tx *transaction.Transaction, txid, digest string, payments map[uint32]*sdk.Payment) (depositRecords, *DepositResult, error) {
	records, err := readDepositRecords(nw.depositPath)
	if err != nil {
		return nil, nil, DepositUnavailable
	}
	if record, recorded := records[txid]; recorded {
		replay, err := nw.replayDeposit(ctx, tx, txid, digest, payments, record)
		return nil, replay, err
	}
	userID, err := nw.depositWalletUserID(ctx)
	if err != nil {
		return nil, nil, err
	}
	if userID != nil {
		rows, err := nw.depositWalletOutputs(ctx, *userID, txid)
		if err != nil {
			return nil, nil, DepositUnavailable
		}
		for _, row := range rows {
			if payments[row.Vout] != nil {
				return nil, nil, nw.depositConflict(ctx)
			}
		}
	}
	return records, nil, nil
}

func (nw *NodeWallet) replayDeposit(ctx context.Context, tx *transaction.Transaction, txid, digest string, payments map[uint32]*sdk.Payment, record depositRecord) (*DepositResult, error) {
	if record.Digest != digest {
		return nil, nw.depositConflict(ctx)
	}
	if record.Satoshis == nil {
		return nil, nw.invalidDepositAmount(ctx)
	}
	satoshis, err := nw.depositWalletCredit(ctx, tx, txid, payments)
	if err == DepositConflict {
		return nil, nw.depositConflict(ctx)
	}
	if err != nil {
		return nil, err
	}
	if *record.Satoshis != satoshis {
		return nil, nw.invalidDepositAmount(ctx)
	}
	// Finish the durability step if the prior write renamed the record but
	// failed to sync its directory.
	if err := syncDepositRecords(nw.depositPath); err != nil {
		return nil, DepositUnavailable
	}
	return nw.depositResult(ctx, txid, satoshis)
}

func (nw *NodeWallet) depositResult(ctx context.Context, txid string, satoshis uint64) (*DepositResult, error) {
	balance, err := BasketSatoshis(ctx, nw.inner, wdk.BasketNameForChange, "anvil")
	if err != nil {
		return nil, DepositUnavailable
	}
	return &DepositResult{TxID: txid, Satoshis: satoshis, DefaultBalance: balance}, nil
}

func (nw *NodeWallet) validateInternalizeBEEF(ctx context.Context, beef []byte) (*spv.Result, bool, error) {
	result, err := nw.validator.ValidateBEEF(ctx, beef)
	if err != nil || result.Confidence == spv.ConfidenceInvalid {
		return result, false, err
	}
	nw.logger.Info("internalize: BEEF validated",
		"spv_verified", result.Confidence == spv.ConfidenceSPVVerified,
		"unconfirmed", result.Confidence == spv.ConfidenceUnconfirmed)
	return result, true, nil
}

func depositPayments(outputs []sdk.InternalizeOutput) (map[uint32]*sdk.Payment, error) {
	if len(outputs) == 0 {
		return nil, DepositInvalid
	}
	payments := make(map[uint32]*sdk.Payment, len(outputs))
	for _, output := range outputs {
		if output.Protocol != sdk.InternalizeProtocolWalletPayment || output.InsertionRemittance != nil {
			return nil, DepositNotPayment
		}
		p := output.PaymentRemittance
		if p == nil || p.SenderIdentityKey == nil || len(p.DerivationPrefix) == 0 || len(p.DerivationSuffix) == 0 {
			return nil, DepositInvalid
		}
		if _, duplicate := payments[output.OutputIndex]; duplicate {
			return nil, DepositInvalid
		}
		payments[output.OutputIndex] = p
	}
	return payments, nil
}

func validateDepositScripts(ctx context.Context, wallet sdk.Interface, tx *transaction.Transaction, payments map[uint32]*sdk.Payment) (uint64, error) {
	var sats uint64
	for index, payment := range payments {
		lock, err := depositLock(ctx, wallet, payment)
		output := tx.Outputs[index]
		if ctx.Err() != nil {
			return 0, DepositUnavailable
		}
		if err != nil || output.LockingScript == nil || !bytes.Equal(*lock, *output.LockingScript) {
			return 0, DepositNotToNode
		}
		sats += output.Satoshis
	}
	return sats, nil
}

func depositKeyID(payment *sdk.Payment) brc29.KeyID {
	// The deposit decoder has already checked that re-encoding yields
	// the exact strings received on the wire.
	return brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(payment.DerivationPrefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(payment.DerivationSuffix),
	}
}

// BRC-29 (payments/0029.md) uses protocol [2,"3241645161d8"], the
// space-separated remittance key ID and the sender as counterparty. The
// recipient requests its own BRC-42 child public key (forSelf=true).
func depositLock(ctx context.Context, wallet sdk.Interface, payment *sdk.Payment) (*script.Script, error) {
	forSelf := true
	keyID := depositKeyID(payment)
	key, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{
		EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID: brc29.Protocol,
			KeyID:      keyID.String(),
			Counterparty: sdk.Counterparty{
				Type: sdk.CounterpartyTypeOther, Counterparty: payment.SenderIdentityKey,
			},
		},
		ForSelf: &forSelf,
	}, "anvil")
	if err != nil || key == nil || key.PublicKey == nil {
		return nil, DepositNotToNode
	}
	address, err := script.NewAddressFromPublicKey(key.PublicKey, chainnet.Active().MainnetAddresses())
	if err != nil {
		return nil, err
	}
	return p2pkh.Lock(address)
}

func broadcastDeposit(ctx context.Context, broadcaster DepositBroadcaster, tx *transaction.Transaction, txid string) error {
	if broadcaster == nil || ctx.Err() != nil {
		return DepositUnavailable
	}
	result, err := broadcaster.BroadcastToARCTxContextWithOptions(ctx, tx, txrelay.SubmitOptions{ResolveDuplicates: true})
	if err != nil || result == nil || result.TxID != txid {
		return DepositUnavailable
	}
	if walletBroadcastRefused(txid, result) || result.Status == "DOUBLE_SPEND_ATTEMPTED" {
		return DepositRejected
	}
	if !walletBroadcastAccepted(txid, result) {
		return DepositUnavailable
	}
	return nil
}

func (nw *NodeWallet) depositConflict(ctx context.Context) error {
	nw.logger.WarnContext(ctx, "wallet deposit conflict")
	return DepositConflict
}

func (nw *NodeWallet) depositWalletUserID(ctx context.Context) (*int, error) {
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, DepositUnavailable
	}
	userID, err := providerWalletUserID(ctx, nw.provider, identity.PublicKey.ToDERHex())
	if err != nil {
		return nil, DepositUnavailable
	}
	return userID, nil
}

func (nw *NodeWallet) depositWalletOutputs(ctx context.Context, userID int, txid string) ([]*entity.Output, error) {
	return nw.provider.OutputsEntity().Read().UserID().Equals(userID).TxID().Equals(txid).Find(ctx)
}

// Replay checks payment rows. An injected funding-index inconsistency is fenced (N3).
// A double-spend concurrent with the replay reads can affect one response.
// The next retry sees the failed action (N4).
func (nw *NodeWallet) depositWalletCredit(ctx context.Context, tx *transaction.Transaction, txid string, payments map[uint32]*sdk.Payment) (uint64, error) {
	userID, err := nw.depositWalletUserID(ctx)
	if err != nil {
		return 0, err
	}
	if userID == nil {
		return 0, DepositConflict
	}
	actions, err := nw.provider.TransactionEntity().Read().UserID().Equals(*userID).
		TxID().Equals(txid).Find(ctx)
	if err != nil {
		return 0, DepositUnavailable
	}
	if len(actions) != 1 {
		return 0, DepositConflict
	}
	action := actions[0]
	if err := depositActionError(action.Status); err != nil {
		return 0, err
	}
	// Include spent outputs and look across baskets. A legacy basket insertion
	// replaces the original payment remittance and therefore conflicts.
	rows, err := nw.depositWalletOutputs(ctx, *userID, txid)
	if err != nil {
		return 0, DepositUnavailable
	}
	matched := make(map[uint32]bool, len(payments))
	var sats uint64
	for _, row := range rows {
		payment := payments[row.Vout]
		if payment == nil {
			continue
		}
		if row.TransactionID != action.ID || row.BasketName == nil || *row.BasketName == "" {
			return 0, DepositConflict
		}
		if err := depositActionError(row.TxStatus); err != nil {
			return 0, err
		}
		output := tx.Outputs[row.Vout]
		if matched[row.Vout] || row.DerivationPrefix == nil || row.DerivationSuffix == nil || row.SenderIdentityKey == nil ||
			row.Satoshis < 0 || uint64(row.Satoshis) != output.Satoshis ||
			output.LockingScript == nil || !bytes.Equal(row.LockingScript, *output.LockingScript) {
			return 0, DepositConflict
		}
		key := depositKeyID(payment)
		if *row.DerivationPrefix != key.DerivationPrefix || *row.DerivationSuffix != key.DerivationSuffix ||
			*row.SenderIdentityKey != payment.SenderIdentityKey.ToDERHex() {
			return 0, DepositConflict
		}
		matched[row.Vout] = true
		sats += uint64(row.Satoshis)
	}
	if len(matched) != len(payments) {
		return 0, DepositConflict
	}
	return sats, nil
}

func depositActionError(status wdk.TxStatus) error {
	switch status {
	case wdk.TxStatusUnproven, wdk.TxStatusCompleted:
		return nil
	case wdk.TxStatusFailed, wdk.TxStatusAborted:
		return DepositRejected
	default:
		return DepositConflict
	}
}
