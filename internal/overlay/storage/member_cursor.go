package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const memberCursorScoreBytes = 8

// GetMemberSyncCursor returns the member-only score/outpoint cursor. Stores
// upgraded from the score-only format seed it from the legacy interaction key.
func (s *Storage) GetMemberSyncCursor(ctx context.Context, host, topic string) (float64, *transaction.Outpoint, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	body, err := s.db.Get(memberCursorKey(host, topic), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		score, legacyErr := s.GetLastInteraction(ctx, host, topic)
		return score, nil, legacyErr
	}
	if err != nil {
		return 0, nil, fmt.Errorf("storage: get member cursor: %w", err)
	}
	if len(body) != memberCursorScoreBytes && len(body) != memberCursorScoreBytes+36 {
		return 0, nil, fmt.Errorf("storage: member cursor value wrong length %d", len(body))
	}
	score := math.Float64frombits(binary.BigEndian.Uint64(body[:memberCursorScoreBytes]))
	if len(body) == memberCursorScoreBytes {
		return score, nil, nil
	}
	after := transaction.NewOutpointFromBytes(body[memberCursorScoreBytes:])
	if after == nil {
		return 0, nil, errors.New("storage: invalid member cursor outpoint")
	}
	return score, after, nil
}

// UpdateMemberSyncCursor atomically stores the exact member page boundary and
// mirrors its score to the legacy interaction key for downgrade compatibility.
func (s *Storage) UpdateMemberSyncCursor(ctx context.Context, host, topic string, score float64, after *transaction.Outpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	body := make([]byte, memberCursorScoreBytes, memberCursorScoreBytes+36)
	binary.BigEndian.PutUint64(body, math.Float64bits(score))
	if after != nil {
		body = append(body, after.Bytes()...)
	}
	legacy := make([]byte, memberCursorScoreBytes)
	copy(legacy, body[:memberCursorScoreBytes])
	batch := new(leveldb.Batch)
	batch.Put(memberCursorKey(host, topic), body)
	batch.Put(peerKey(host, topic), legacy)
	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("storage: put member cursor: %w", err)
	}
	return nil
}
