package channels

import (
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
)

const (
	TransactionVersion uint32       = 1
	SignatureHash      sighash.Flag = sighash.AllForkID
	FinalSequence      uint32       = 0xffffffff
	RefundSequence     uint32       = 0xfffffffe
	MaxSatoshis        uint64       = 2_100_000_000_000_000
)

type FundingInput struct {
	TxID            string
	Vout            uint32
	SourceOutput    *transaction.TransactionOutput
	UnlockingScript *script.Script
}

func BuildDeposit(inputs []FundingInput, outputs []*transaction.TransactionOutput) (*transaction.Transaction, error) {
	if len(inputs) == 0 || len(outputs) == 0 {
		return nil, fmt.Errorf("deposit needs inputs and outputs")
	}
	tx := transaction.NewTransaction()
	tx.Version = TransactionVersion
	for _, funding := range inputs {
		h, err := chainhash.NewHashFromHex(funding.TxID)
		if err != nil || funding.SourceOutput == nil || funding.SourceOutput.LockingScript == nil || !funding.SourceOutput.LockingScript.IsP2PKH() {
			return nil, fmt.Errorf("invalid funding input")
		}
		in := &transaction.TransactionInput{SourceTXID: h, SourceTxOutIndex: funding.Vout, SequenceNumber: FinalSequence, UnlockingScript: funding.UnlockingScript}
		in.SetSourceTxOutput(funding.SourceOutput)
		tx.AddInput(in)
	}
	for _, output := range outputs {
		if output == nil || output.LockingScript == nil {
			return nil, fmt.Errorf("invalid deposit output")
		}
		tx.AddOutput(output)
	}
	return tx, nil
}

func BuildRefund(depositTxID string, depositVout uint32, value, fee uint64, lockTime uint32, channelScript, payerScript *script.Script) (*transaction.Transaction, error) {
	if value > MaxSatoshis || fee >= value || lockTime == 0 || lockTime >= 500_000_000 || channelScript == nil || payerScript == nil {
		return nil, fmt.Errorf("invalid refund terms")
	}
	tx, err := channelSpend(depositTxID, depositVout, value, channelScript, RefundSequence, lockTime)
	if err != nil {
		return nil, err
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: value - fee, LockingScript: payerScript})
	return tx, nil
}

func BuildSplit(depositTxID string, depositVout uint32, value, fee, amount uint64, channelScript, payerScript, nodeScript *script.Script) (*transaction.Transaction, error) {
	if value > MaxSatoshis || fee >= value || amount == 0 || amount > value-fee || channelScript == nil || payerScript == nil || nodeScript == nil {
		return nil, fmt.Errorf("invalid split terms")
	}
	tx, err := channelSpend(depositTxID, depositVout, value, channelScript, FinalSequence, 0)
	if err != nil {
		return nil, err
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: amount, LockingScript: nodeScript})
	if change := value - fee - amount; change > 0 {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: change, LockingScript: payerScript})
	}
	return tx, nil
}

// BuildReturn is the §4.4 split for node amount 0 (CH2-E, draft open
// question 2): the same final version-1 spend of the deposit, with one output,
// the payer's V − F. BuildSplit refuses amount 0 on purpose; a return is
// built only here.
func BuildReturn(depositTxID string, depositVout uint32, value, fee uint64, channelScript, payerScript *script.Script) (*transaction.Transaction, error) {
	if value > MaxSatoshis || fee >= value || channelScript == nil || payerScript == nil {
		return nil, fmt.Errorf("invalid return terms")
	}
	tx, err := channelSpend(depositTxID, depositVout, value, channelScript, FinalSequence, 0)
	if err != nil {
		return nil, err
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: value - fee, LockingScript: payerScript})
	return tx, nil
}

func BuildClose(split *transaction.Transaction, payerSig, nodeSig []byte) (*transaction.Transaction, error) {
	if split == nil || split.Version != TransactionVersion || split.LockTime != 0 || len(split.Inputs) != 1 || split.Inputs[0].SequenceNumber != FinalSequence {
		return nil, fmt.Errorf("close requires a final version-1 split")
	}
	unlock, err := ChannelUnlockingScript(payerSig, nodeSig)
	if err != nil {
		return nil, err
	}
	closeTx := split.Clone()
	closeTx.Inputs[0].UnlockingScript = unlock
	return closeTx, nil
}

func channelSpend(txid string, vout uint32, value uint64, lockingScript *script.Script, sequence, lockTime uint32) (*transaction.Transaction, error) {
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil || len(txid) != 64 || txid != lowerHex(txid) {
		return nil, fmt.Errorf("invalid deposit txid")
	}
	tx := transaction.NewTransaction()
	tx.Version = TransactionVersion
	tx.LockTime = lockTime
	in := &transaction.TransactionInput{SourceTXID: h, SourceTxOutIndex: vout, SequenceNumber: sequence}
	in.SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: value, LockingScript: lockingScript})
	tx.AddInput(in)
	return tx, nil
}

func SignatureHashFor(tx *transaction.Transaction) ([]byte, error) {
	if tx == nil || tx.Version != TransactionVersion || len(tx.Inputs) != 1 {
		return nil, fmt.Errorf("invalid channel transaction")
	}
	return tx.CalcInputSignatureHash(0, SignatureHash)
}
