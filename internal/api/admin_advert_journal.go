package api

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type advertRevokeState string

const (
	advertReserved  advertRevokeState = "reserved"
	advertSubmitted advertRevokeState = "submitted"
	advertAdmitted  advertRevokeState = "admitted"
	advertDone      advertRevokeState = "done"
	// lost: a competing spend settled the withdrawal's inputs. It changed no
	// store and nothing retries it; doctor names the output.
	advertLost advertRevokeState = "lost"
)

type advertRevocation struct {
	Selection string
	Outpoints []transaction.Outpoint
	State     advertRevokeState
	Reference []byte
	TxID      *chainhash.Hash
	Fee       uint64
}

type advertJournal struct {
	a       *AdminAdvertisements
	entries []advertRevocation
	posting map[string]nodepost.Status
	shared  map[string]nodepost.Entry
}

var (
	errAdvertJournalBlocked = errors.New("advertisement revocation journal blocked")
	errAdvertLost           = errors.New("advertisement withdrawal lost to a competing spend")
)

func (a *AdminAdvertisements) readAdvertJournal() (*advertJournal, error) {
	if a.Poster == nil {
		return nil, errAdvertJournalBlocked
	}
	j := &advertJournal{a: a}
	return j.readShared()
}

func (rev advertRevocation) spendsSelection(tx *transaction.Transaction) bool {
	inputs := make(map[transaction.Outpoint]bool, len(tx.Inputs))
	for _, input := range tx.Inputs {
		if input.SourceTXID == nil {
			return false
		}
		inputs[transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}] = input.UnlockingScript != nil && len(*input.UnlockingScript) != 0
	}
	for _, outpoint := range rev.Outpoints {
		if !inputs[outpoint] {
			return false
		}
		delete(inputs, outpoint)
	}
	return true
}

func (j *advertJournal) find(key string, done bool) int {
	for i := len(j.entries) - 1; i >= 0; i-- {
		if rev := j.entries[i]; rev.Selection == key && (rev.State == advertDone) == done {
			return i
		}
	}
	return -1
}

func (rev *advertRevocation) readOutpoints(values []string) bool {
	for _, value := range values {
		op, err := transaction.OutpointFromString(value)
		if err != nil {
			return false
		}
		rev.Outpoints = append(rev.Outpoints, *op)
	}
	return true
}
