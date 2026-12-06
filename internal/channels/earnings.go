package channels

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// CH2-C: a closed channel's node output belongs to the node's earnings. It is
// inserted into the EP earnings basket, never default or bond, through the
// same InternalizeEarnings every payment transport uses, with the derivation
// Withdraw signs with. The close is its own transaction, so the output is
// never combined with another received payment (draft §7.1).

const closeEarningsDescription = "Payment channel close"

// EarningsPot inserts close outputs through the node wallet handle. A handle
// that carries the pots lock (the API's wallet) inserts under it, like the
// gate's own insertions, so the scanner and Withdraw never run in between.
type EarningsPot struct{ wallet sdk.Interface }

func NewEarningsPot(wallet sdk.Interface) *EarningsPot {
	if wallet == nil {
		return nil
	}
	return &EarningsPot{wallet: wallet}
}

// EarningsDerivation is the signing tuple of a channel's node key N: the
// channel protocol, the channelId and the payer's identity key, the same
// arguments the node derived N with (keyArgs), so Withdraw's ForSelf public
// key and CreateSignature land on the output's key.
func EarningsDerivation(record *Record) anvilwallet.EarningsDerivation {
	return anvilwallet.EarningsDerivation{
		Protocol: sdk.Protocol{SecurityLevel: 2, Protocol: ProtocolName}, KeyID: record.ChannelID, Counterparty: record.PayerIdentityKey,
	}
}

// nodeOutputIndex finds the output of the close paid to the node key. ok is
// false when the close pays the node nothing (a return, CH2-E).
func nodeOutputIndex(record *Record, tx *transaction.Transaction) (uint32, bool, error) {
	node, err := hex.DecodeString(record.NodeKey)
	if err != nil {
		return 0, false, err
	}
	nodeScript, err := P2PKHScript(node)
	if err != nil {
		return 0, false, err
	}
	for i, output := range tx.Outputs {
		if output.LockingScript != nil && bytes.Equal(*output.LockingScript, *nodeScript) && output.Satoshis != 0 {
			return uint32(i), true, nil
		}
	}
	return 0, false, nil
}

// closePaysNode reports whether the stored close has a node output at all; a
// return (CH2-E) has none.
func closePaysNode(record *Record) (bool, error) {
	tx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		return false, err
	}
	_, ok, err := nodeOutputIndex(record, tx)
	return ok, err
}

// InternalizeClose inserts the close's node output once. It is refused, with
// no error, when the earnings basket already holds that outpoint, so a retry
// after a lost answer (the record's EarningsInserted flag not yet stored)
// never inserts twice; the record flag is the caller's.
func (p *EarningsPot) InternalizeClose(ctx context.Context, record *Record) error {
	if record == nil || record.State != StateClosed || len(record.CloseBEEF) == 0 {
		return errors.New("the channel is not closed with a proof")
	}
	tx, err := transaction.NewTransactionFromBEEF(record.CloseBEEF)
	if err != nil {
		return fmt.Errorf("parse stored close: %w", err)
	}
	if tx.TxID().String() != record.CloseTxID {
		return errors.New("stored close proof names another transaction")
	}
	index, ok, err := nodeOutputIndex(record, tx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	known, err := p.known(ctx, record.CloseTxID, index)
	if err != nil {
		return fmt.Errorf("read earnings: %w", err)
	}
	if known {
		return nil
	}
	return anvilwallet.InternalizeEarnings(ctx, p.wallet, record.CloseBEEF, index, EarningsDerivation(record), closeEarningsDescription, nil, Originator)
}

// known reports whether the earnings basket already holds txid:index, in
// bounded pages.
func (p *EarningsPot) known(ctx context.Context, txid string, index uint32) (bool, error) {
	found := false
	err := anvilwallet.EachOutput(ctx, p.wallet, sdk.ListOutputsArgs{Basket: anvilwallet.EarningsBasket}, Originator, func(output sdk.Output) bool {
		if output.Outpoint.Index == index && output.Outpoint.Txid.String() == txid {
			found = true
			return false
		}
		return true
	})
	return found, err
}
