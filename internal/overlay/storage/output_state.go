package storage

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type OutputState uint8

const (
	OutputUnknown OutputState = iota
	OutputAbsent
	OutputLive
	OutputSpent
)

var ErrUnreadableOutput = &errclass.FixedClass{Class: "storage_unreadable_output", Message: "unreadable overlay output"}

// OutputState reads only the primary and checks that its identity matches the key.
func (s *Storage) OutputState(topic string, op *transaction.Outpoint) (OutputState, error) {
	return ReadOutputState(s.db, topic, op)
}

// ReadOutputState reads the primary from the caller's read view, without BEEF.
func ReadOutputState(view interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}, topic string, op *transaction.Outpoint) (OutputState, error) {
	if op == nil {
		return OutputUnknown, errors.New("storage: nil outpoint")
	}
	body, err := view.Get(outputKey(topic, op), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return OutputAbsent, nil
	}
	if err != nil {
		return OutputUnknown, err
	}
	return decodeOutputState(body, topic, op)
}

func decodeOutputState(body []byte, topic string, op *transaction.Outpoint) (OutputState, error) {
	var rec struct {
		record
		Index *uint32 `json:"index"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return OutputUnknown, fmt.Errorf("%w: %w", ErrUnreadableOutput, err)
	}
	if rec.Index == nil || *rec.Index != op.Index || rec.Topic != topic || rec.TxidHex != op.Txid.String() {
		return OutputUnknown, ErrUnreadableOutput
	}
	if rec.Spent {
		return OutputSpent, nil
	}
	return OutputLive, nil
}
