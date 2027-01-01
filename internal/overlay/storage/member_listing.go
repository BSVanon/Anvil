package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// MaxMemberScanEntries bounds how many index entries one member listing call
// walks, whether or not they yield an output. Spent and missing entries do not
// count toward the page limit, so without a bound a long run of them would hold
// a read open for the whole run. It is 100,000: a lookup and a small record
// read each, about a tenth of a second on a warm disk. A page that reaches it
// returns what it found plus the position it stopped at, so the caller's
// cursor still advances past the run.
const MaxMemberScanEntries = 100_000

// MemberScanBound is the bound in force. It is MaxMemberScanEntries; tests
// lower it to exercise the bound without writing 100,000 entries.
var MemberScanBound = MaxMemberScanEntries

// memberScanCtxEvery is how many entries are walked between context checks.
const memberScanCtxEvery = 64

// MemberScanResume is where a bounded listing stopped: the last entry it
// walked, returned or not.
type MemberScanResume struct {
	Score float64
	After transaction.Outpoint
}

// FindMemberUTXOsForTopic is ScanMemberUTXOsForTopic without the resume
// position.
func (s *Storage) FindMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	for {
		out, resume, err := s.ScanMemberUTXOsForTopic(ctx, topic, since, after, limit, includeBEEF)
		if err != nil || topic != topics.IdentityTopicName || len(out) != 0 || resume == nil {
			return out, err
		}
		// The listing without a wire resume must cross empty scan windows
		// itself, or a run of hidden identity outputs would look like EOF.
		since, after = resume.Score, &resume.After
	}
}

// ScanMemberUTXOsForTopic scans the ordinary score index from (since, after),
// excluding after. It is used only by the authenticated member sync route. It
// walks at most MaxMemberScanEntries entries and checks ctx as it goes. When
// the bound ends the walk before the limit or the end of the index, resume is
// the last entry walked.
func (s *Storage) ScanMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBEEF bool) ([]*engine.Output, *MemberScanResume, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	lo := topicIndexLowerBound(topic, since)
	if after != nil {
		lo = keyAfter(topicIndexKey(topic, since, after))
	}
	iter := s.db.NewIterator(&util.Range{Start: lo, Limit: topicIndexUpperBound(topic)}, nil)
	defer iter.Release()
	check, release, err := s.OpenTopicOutputFilter(ctx, topic)
	defer release()
	if err != nil || check == nil {
		return nil, nil, err
	}
	out := make([]*engine.Output, 0)
	var resume *MemberScanResume
	scanned := 0
	for iter.Next() {
		if limit > 0 && uint32(len(out)) >= limit {
			break
		}
		if scanned == MemberScanBound {
			break
		}
		scanned++
		if scanned%memberScanCtxEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		txidHex, vout, ok := parseTopicIndexKey(iter.Key())
		if !ok {
			continue
		}
		op, err := outpointFromHex(txidHex, vout)
		if err != nil {
			continue
		}
		if score, scoreOK := parseTopicIndexScore(iter.Key(), topic); scoreOK {
			resume = &MemberScanResume{Score: score, After: *op}
		}
		visible, err := check(op)
		if err != nil {
			return nil, nil, err
		}
		if !visible {
			continue
		}
		rec, err := s.loadRecord(op, &topic)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			return nil, nil, err
		}
		if rec.Spent {
			continue
		}
		item := rec.toEngineOutput()
		if err := s.hydrate(item, includeBEEF); err != nil {
			return nil, nil, err
		}
		out = append(out, item)
	}
	if err := iter.Error(); err != nil {
		return nil, nil, fmt.Errorf("storage: iterate member score index: %w", err)
	}
	if scanned < MemberScanBound || (limit > 0 && uint32(len(out)) >= limit) {
		resume = nil
	}
	return out, resume, nil
}
