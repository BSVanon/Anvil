package envelope

import (
	"fmt"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// ScanPublicExactTopic visits the public envelopes of one exact topic newest
// first, durable and in-memory merged, until visit returns false or maxScan
// records have been visited (maxScan <= 0 means no bound). Unlike
// QueryPublicExactTopic it never builds a result slice: a caller that keeps
// only a few matches holds only those. newerThan applies as it does there.
func (s *Store) ScanPublicExactTopic(topic string, maxScan int, newerThan int64, visit func(*Envelope) bool) error {
	s.mu.RLock()
	ephemeral := selectEnvelopes(s.ephemeralPublicByTopic[topic], maxScan, PageCursor{}, newerThan)
	s.mu.RUnlock()

	iter := s.db.NewIterator(util.BytesPrefix(indexTopicPrefix(prefixExactPublic, topic)), nil)
	defer iter.Release()

	nextDurable := func() *Envelope {
		for iter.Next() {
			data, err := s.db.Get(iter.Value(), nil)
			if err != nil {
				continue
			}
			env, err := UnmarshalEnvelope(data)
			if err != nil {
				continue
			}
			return env
		}
		return nil
	}

	durable := nextDurable()
	visited := 0
	for durable != nil || len(ephemeral) > 0 {
		var env *Envelope
		if durable != nil && (len(ephemeral) == 0 || envelopeBefore(durable, ephemeral[0])) {
			env, durable = durable, nextDurable()
		} else {
			env, ephemeral = ephemeral[0], ephemeral[1:]
		}
		if newerThan > 0 && env.Timestamp <= newerThan {
			break
		}
		visited++
		if (maxScan > 0 && visited > maxScan) || !visit(env) {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("iterate durable index: %w", err)
	}
	return nil
}
