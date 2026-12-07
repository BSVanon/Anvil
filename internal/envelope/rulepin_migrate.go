package envelope

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var rulePinMigrated = []byte("m:topic-rule-pins-v1")

const rulePinMigrationBatch = 500

// RulePinMigration counts what MigrateTopicRulePins did.
type RulePinMigration struct {
	Ran           bool
	Topics        int // topics with a stored public envelope
	Pinned        int
	FutureIgnored int // envelopes dated past now plus skew, not considered
	Unreadable    int
}

// migrationNewest is what the migration keeps of a topic's newest envelope.
type migrationNewest struct {
	id     string
	ts     int64
	pubkey string
	mon    *Monetization
}

// MigrateTopicRulePins runs once per store, marked by a key: for each topic
// with stored durable public envelopes it takes the newest one dated no later
// than now plus the skew, and when that envelope carries a rule, pins its
// signer with it (source learned). A far-future envelope is therefore not
// considered. An unreadable record is skipped and counted; boot never fails
// on one. Call after SetMaxFutureSkew.
func (s *Store) MigrateTopicRulePins(now time.Time) (RulePinMigration, error) {
	var report RulePinMigration
	if _, err := s.db.Get(rulePinMigrated, nil); err == nil {
		return report, nil
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return report, err
	}
	report.Ran = true
	newest := make(map[string]migrationNewest)
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		env, err := UnmarshalEnvelope(iter.Value())
		if err != nil {
			report.Unreadable++
			continue
		}
		if env.Private || env.Topic == rulePinHeartbeatTopic {
			continue
		}
		if s.tooFarAhead(env.Timestamp, now) {
			report.FutureIgnored++
			continue
		}
		id := envelopeOrderID(env)
		if cur, ok := newest[env.Topic]; !ok || env.Timestamp > cur.ts || (env.Timestamp == cur.ts && id < cur.id) {
			newest[env.Topic] = migrationNewest{id: id, ts: env.Timestamp, pubkey: env.Pubkey, mon: env.Monetization}
		}
	}
	iter.Release()
	if err := iter.Error(); err != nil {
		return report, err
	}
	report.Topics = len(newest)

	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	batch := new(leveldb.Batch)
	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}
		err := s.db.Write(batch, nil)
		batch.Reset()
		return err
	}
	for topic, env := range newest {
		if !RuleBearing(env.mon) {
			continue
		}
		if existing, err := s.readRulePin(topic); err != nil || existing != nil {
			continue
		}
		batch.Put(rulePinKey(topic), encodePin(&RulePin{Topic: topic, Signer: strings.ToLower(env.pubkey),
			Monetization: env.mon, Timestamp: env.ts, Source: RuleSourceLearned}))
		report.Pinned++
		if batch.Len() >= rulePinMigrationBatch {
			if err := flush(); err != nil {
				return report, err
			}
		}
	}
	batch.Put(rulePinMigrated, []byte("1"))
	if err := flush(); err != nil {
		return report, err
	}
	slog.Info("topic rule pins migrated", "topics", report.Topics, "pinned", report.Pinned,
		"future_ignored", report.FutureIgnored, "unreadable", report.Unreadable)
	return report, nil
}
