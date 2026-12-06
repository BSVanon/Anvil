package channels

import (
	"encoding/hex"
	"fmt"
)

// validateRecord checks a stored channel record whole before the store trusts
// it: keys, deposit terms, the refund signature, the state machine and the
// latest accepted update.
func validateRecord(r *Record) error {
	if r == nil || len(r.ChannelID) != 64 || r.ChannelID != lowerHex(r.ChannelID) {
		return fmt.Errorf("invalid channelId")
	}
	if _, err := parsePublicKey(r.PayerIdentityKey); err != nil {
		return err
	}
	if _, err := parsePublicKey(r.PayerKey); err != nil {
		return err
	}
	if _, err := parsePublicKey(r.NodeKey); err != nil {
		return err
	}
	if len(r.DepositTxID) != 64 || r.DepositTxID != lowerHex(r.DepositTxID) || r.DepositValue == 0 || r.DepositValue > MaxSatoshis || r.Fee >= r.DepositValue {
		return fmt.Errorf("invalid deposit terms")
	}
	if r.RefundLockTime == 0 || r.RefundLockTime >= 500_000_000 || r.CloseDueHeight >= r.RefundLockTime || r.OpenedAt <= 0 {
		return fmt.Errorf("invalid channel lock")
	}
	if err := validateTransactionSignatureHex(r.RefundSignature); err != nil {
		return fmt.Errorf("invalid refund signature: %w", err)
	}
	refund, err := refundFor(r)
	if err != nil {
		return fmt.Errorf("invalid refund: %w", err)
	}
	digest, err := SignatureHashFor(refund)
	if err != nil {
		return fmt.Errorf("invalid refund digest: %w", err)
	}
	nodeKey, err := parsePublicKey(r.NodeKey)
	if err != nil {
		return err
	}
	refundSignature, err := hex.DecodeString(r.RefundSignature)
	if err != nil || verifyTransactionSignature(refundSignature, digest, nodeKey) != nil {
		return fmt.Errorf("refund signature does not verify")
	}
	switch r.State {
	case StateOpened, StateAwaitingConfirmation, StateActive, StateClosing, StateClosed, StateRefunded:
	default:
		return fmt.Errorf("invalid channel state")
	}
	if r.LastAmount > r.DepositValue-r.Fee || (r.LastSequence == 0) != (r.LastAmount == 0) {
		return fmt.Errorf("invalid update state")
	}
	switch r.State {
	case StateOpened:
		if len(r.DepositBEEF) != 0 || len(r.ConfirmationBEEF) != 0 || r.LastSequence != 0 {
			return fmt.Errorf("opened channel contains funded state")
		}
	case StateAwaitingConfirmation:
		// A kept proof (CH2-P5 recheck) is allowed only once the deposit has confirmed.
		if len(r.DepositBEEF) == 0 || (len(r.ConfirmationBEEF) != 0 && !r.Confirmed) {
			return fmt.Errorf("awaiting channel has invalid proof state")
		}
	case StateActive, StateClosing, StateClosed:
		if len(r.DepositBEEF) == 0 {
			return fmt.Errorf("credited channel lacks its proof")
		}
		// A return of a never-confirmed deposit (K5) closes with no update and
		// no confirmation proof; anything that held an update has one.
		if len(r.ConfirmationBEEF) == 0 && (r.State == StateActive || r.LastSequence != 0) {
			return fmt.Errorf("credited channel lacks its proof")
		}
	}
	if err := validateCloseState(r); err != nil {
		return err
	}
	if len(r.DepositBEEF) != 0 {
		if err := validatePersistedDeposit(r.DepositBEEF, r); err != nil {
			return err
		}
	}
	if len(r.ConfirmationBEEF) != 0 {
		if err := validatePersistedDeposit(r.ConfirmationBEEF, r); err != nil {
			return err
		}
	}
	if r.LastSequence > 0 {
		if err := validateTransactionSignatureHex(r.LatestSignature); err != nil {
			return fmt.Errorf("invalid latest signature: %w", err)
		}
		latest, _ := hex.DecodeString(r.LatestSignature)
		if err := verifyUpdateSignature(r, r.LastAmount, latest); err != nil {
			return fmt.Errorf("latest signature does not verify: %w", err)
		}
	}
	return nil
}
