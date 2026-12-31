package storage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	deleteTopicPageSize = 256
	deleteTopicBatchMax = 4096
)

var (
	errDeleteTopicNoProgress = errors.New("storage: topic deletion made no progress")
	errInvalidTopicOutputKey = errors.New("storage: invalid topic output key")
	errDeleteAnnotatedTopic  = errors.New("storage: cannot delete a topic with registered annotations")
)

type topicOutput struct {
	key      []byte
	outpoint *transaction.Outpoint
}

// DeleteTopic removes every stored output belonging to topic through the same
// deletion primitive used by the engine. Records of other topics sharing a
// transaction remain intact.
func (s *Storage) DeleteTopic(ctx context.Context, topic string) error {
	if batchAnnotators.lookup(topic).fn != nil || spendAnnotators.lookup(topic).fn != nil {
		return errDeleteAnnotatedTopic
	}
	return s.deleteTopic(ctx, topic, func(batch *leveldb.Batch) error {
		return s.db.Write(batch, nil)
	})
}

func (s *Storage) deleteTopic(ctx context.Context, topic string, write func(*leveldb.Batch) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	prefix := []byte(prefixOutput + topic + ":")
	for {
		outputs, err := s.topicOutputPage(ctx, prefix)
		if err != nil {
			return err
		}
		if len(outputs) == 0 {
			break
		}
		removed := false
		for _, output := range outputs {
			if err := s.deleteTopicPrefix(ctx, consumerPrefix(topic, output.outpoint), write); err != nil {
				return fmt.Errorf("storage: delete topic consumers: %w", err)
			}
			if err := s.DeleteOutput(ctx, output.outpoint, topic); err != nil {
				return err
			}
			exists, err := s.db.Has(output.key, nil)
			if err != nil {
				return fmt.Errorf("storage: check topic deletion progress: %w", err)
			}
			removed = removed || !exists
		}
		if !removed {
			return errDeleteTopicNoProgress
		}
	}
	if err := s.deleteTopicCompletion(ctx, topic, write); err != nil {
		return fmt.Errorf("storage: sweep topic completion: %w", err)
	}
	for _, family := range []string{
		prefixConsumer, prefixTopicIndex, prefixMerkleIndex,
		prefixProtected, prefixPublicScore,
	} {
		if err := s.deleteTopicPrefix(ctx, []byte(family+topic+":"), write); err != nil {
			return fmt.Errorf("storage: sweep topic family: %w", err)
		}
	}
	return s.resetTopicSize(topic, true)
}

func (s *Storage) deleteTopicCompletion(ctx context.Context, topic string, write func(*leveldb.Batch) error) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	owed := []byte(owedPrefix + topic + ":")
	applied := []byte(prefixApplied + topic + ":")
	for {
		iter := s.db.NewIterator(util.BytesPrefix(owed), nil)
		batch := new(leveldb.Batch)
		valid := 0
		for iter.Next() && batch.Len() < deleteTopicBatchMax {
			if err := ctx.Err(); err != nil {
				iter.Release()
				return err
			}
			pair, validKey := parseOwedKey(iter.Key())
			if validKey && pair.Topic != topic {
				continue
			}
			batch.Delete(iter.Key())
			if validKey {
				valid++
				batch.Delete(appliedKey(topic, &pair.Txid))
			}
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return err
		}
		if batch.Len() == 0 {
			return s.deleteTopicPrefix(ctx, applied, write)
		}
		if err := write(batch); err != nil {
			return err
		}
		if valid != 0 {
			s.changeOwed(topic, -valid)
		}
	}
}

func (s *Storage) topicOutputPage(ctx context.Context, prefix []byte) ([]topicOutput, error) {
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	outputs := make([]topicOutput, 0, deleteTopicPageSize)
	for valid := iter.First(); valid && len(outputs) < deleteTopicPageSize; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		outpoint, err := topicOutpointFromKey(iter.Key(), prefix)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, topicOutput{key: append([]byte(nil), iter.Key()...), outpoint: outpoint})
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate topic: %w", err)
	}
	return outputs, nil
}

func topicOutpointFromKey(key, prefix []byte) (*transaction.Outpoint, error) {
	if len(key) <= len(prefix) || string(key[:len(prefix)]) != string(prefix) {
		return nil, errInvalidTopicOutputKey
	}
	rest := string(key[len(prefix):])
	separator := strings.LastIndexByte(rest, ':')
	if separator != 64 {
		return nil, errInvalidTopicOutputKey
	}
	vout, err := strconv.ParseUint(rest[separator+1:], 10, 32)
	if err != nil {
		return nil, errInvalidTopicOutputKey
	}
	outpoint, err := outpointFromHex(rest[:separator], uint32(vout))
	if err != nil {
		return nil, errInvalidTopicOutputKey
	}
	return outpoint, nil
}

func (s *Storage) deleteTopicPrefix(ctx context.Context, prefix []byte, write func(*leveldb.Batch) error) error {
	for {
		iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
		batch := new(leveldb.Batch)
		for valid := iter.First(); valid && batch.Len() < deleteTopicBatchMax; valid = iter.Next() {
			if err := ctx.Err(); err != nil {
				iter.Release()
				return err
			}
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return err
		}
		if batch.Len() == 0 {
			return nil
		}
		if err := write(batch); err != nil {
			return err
		}
	}
}
