package lookups

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type identityEvidencePassResult struct {
	Paired, Promoted, Repaired, NotIdentity, PendingResolved, Orphans, SiblingsWithheld int
	Unresolved, PermanentlyUnresolved, Unkeyed                                          int
}

type identityEvidencePass struct {
	ctx           context.Context
	w             *identityWriter
	at            int64
	result        identityEvidencePassResult
	unresolved    map[string]struct{}
	pendingChecks map[string]identityPendingCheck
	refused       []identityPassRefusal
	restored      map[string]*identityPassRestore
}

type identityPassRefusal struct {
	op      *transaction.Outpoint
	pending bool
}

// The zero value records a check that left the transaction unresolved.
type identityPendingCheck struct {
	id      string
	refused bool
}

// runEvidencePass runs during exclusive boot, before the engine accepts writes.
func (s *IdentityLookupService) runEvidencePass(ctx context.Context) (identityEvidencePassResult, error) {
	p := identityEvidencePass{
		ctx: ctx, w: s.writer, at: time.Now().Unix(),
		unresolved: make(map[string]struct{}), pendingChecks: make(map[string]identityPendingCheck),
		restored: make(map[string]*identityPassRestore),
	}
	if err := p.w.store.ScanTopicPrimaries(ctx, topics.IdentityTopicName, p.primary); err != nil {
		return p.result, err
	}
	if err := scanPrefix(p.w.db, []byte(identityPendingPrefix), p.pending); err != nil {
		return p.result, err
	}
	revoked, err := p.orphans()
	if err != nil {
		return p.result, err
	}
	for _, refusal := range p.refused {
		if err := p.refuse(refusal.op, refusal.pending); err != nil {
			return p.result, err
		}
	}
	for _, id := range revoked {
		if err := p.withholdSiblings(id); err != nil {
			return p.result, err
		}
	}
	if err := p.repairRestoredRows(); err != nil {
		return p.result, err
	}
	err = scanPrefix(p.w.db, []byte(identityUnresolvedPrefix), p.clearResolved)
	if err != nil {
		return p.result, err
	}
	return p.result, ctx.Err()
}

func (p *identityEvidencePass) step(change func(storage.TopicRevision) error) error {
	return p.w.applyEvent(func(rev storage.TopicRevision) error {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		return change(rev)
	})
}

func (p *identityEvidencePass) primary(row storage.TopicPrimary) error {
	if row.Outcome == storage.TopicPrimaryReadFailed {
		return storage.ErrRead
	}
	op := row.Outpoint
	if op == nil {
		// A malformed key has no outpoint under which a durable mark can live.
		p.result.Unkeyed++
		return nil
	}
	return p.step(func(rev storage.TopicRevision) error {
		suffix := identityEvidenceSuffix(op.Txid, op.Index)
		if row.State == storage.OutputUnknown {
			return p.markUnresolved(rev, suffix)
		}
		if row.Transaction == nil {
			p.pendingChecks[suffix] = identityPendingCheck{}
		}
		id, rid, err := readPairedIdentityRID(suffix, p.w.get)
		if err != nil {
			return err
		}
		spent := row.State == storage.OutputSpent
		if id != "" {
			if spent {
				if err := p.w.commitPassPair(rev, op, id, p.at, false, false, true); err != nil {
					return err
				}
			}
			if row.Transaction == nil {
				return p.markUnresolved(rev, suffix)
			}
			p.result.Paired++
			return nil
		}
		tx := row.Transaction
		if tx == nil {
			return p.markUnresolved(rev, suffix)
		}
		derived, refused, err := p.w.resolvePendingIdentitySpend(p.ctx, op, tx)
		if err != nil {
			return err
		}
		if !refused && derived == "" {
			p.pendingChecks[suffix] = identityPendingCheck{}
			return p.markUnresolved(rev, suffix)
		}
		pending, err := p.w.get(identityPendingPrefix + suffix)
		if err != nil {
			return err
		}
		if pending != nil {
			p.pendingChecks[suffix] = identityPendingCheck{id: derived, refused: refused}
		} else if refused {
			p.refused = append(p.refused, identityPassRefusal{op: op})
		}
		if refused {
			return nil
		}
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if err := p.w.commitPassPair(rev, op, derived, p.at, true, rid != nil, spent); err != nil {
			return err
		}
		if rid == nil {
			p.result.Promoted++
		} else {
			identityRIDMismatch.Add(1)
			p.result.Repaired++
		}
		return nil
	})
}

func (p *identityEvidencePass) pending(key, _ []byte) error {
	op, ok := decodeItemKeyOutpoint(key, identityPendingPrefix)
	if !ok || string(key) != identityPendingPrefix+identityEvidenceSuffix(op.Txid, op.Index) {
		return p.ctx.Err()
	}
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	return p.step(func(rev storage.TopicRevision) error {
		check, checked := p.pendingChecks[suffix]
		var err error
		if !checked {
			check.id, check.refused, err = p.w.resolvePendingIdentitySpend(p.ctx, op, nil)
		}
		if check.refused {
			p.refused = append(p.refused, identityPassRefusal{op: op, pending: true})
			return nil
		}
		if err != nil {
			return err
		}
		if check.id == "" {
			return p.markUnresolved(rev, suffix)
		}
		if err := p.ctx.Err(); err != nil {
			return err
		}
		// Stored primaries keep their evidence. The orphan walk handles
		// absent primaries after pending evidence is promoted.
		if err := p.w.commitResolvedSpend(rev, new(leveldb.Batch), op, check.id, p.at, true); err != nil {
			return err
		}
		p.result.PendingResolved++
		return nil
	})
}

func (p *identityEvidencePass) orphans() ([]string, error) {
	var revokedIDs []string
	var id string
	var revoked bool
	err := scanPrefix(p.w.db, []byte(identityRVOPrefix), func(key, _ []byte) error {
		nextID, suffix, _ := strings.Cut(string(key[len(identityRVOPrefix):]), ":")
		op, ok := decodeItemKeyOutpoint([]byte(suffix), "")
		if !isIdentityHex(nextID, 64) || !ok || suffix != identityEvidenceSuffix(op.Txid, op.Index) {
			return p.ctx.Err()
		}
		if nextID != id {
			if revoked {
				revokedIDs = append(revokedIDs, id)
			}
			body, err := p.w.get(identityGonePrefix + nextID)
			if err != nil {
				return err
			}
			id, revoked = nextID, body != nil
		}
		return p.step(func(rev storage.TopicRevision) error {
			state, err := p.w.store.OutputState(topics.IdentityTopicName, op)
			if errors.Is(err, storage.ErrUnreadableOutput) {
				return nil // The primary scan recorded the unreadable row.
			}
			if err != nil || (!revoked && state != storage.OutputAbsent) {
				return err
			}
			// Revoked ids are checked again by the sibling walk, which
			// counts their stray rows.
			matches, err := p.w.matchesIdentitySibling(id, suffix, !revoked)
			if err != nil || !matches {
				return err
			}
			if revoked {
				code, _, err := p.w.readWithheld(suffix)
				if err != nil {
					return err
				}
				if code == identityRevelationRevoked {
					p.restored[suffix] = &identityPassRestore{op: op}
					return nil
				}
			}
			if state != storage.OutputAbsent {
				return nil
			}
			if err := p.w.commitPassOrphan(rev, op, id, p.at, revoked); err != nil {
				return err
			}
			revoked = true
			p.result.Orphans++
			return nil
		})
	})
	if revoked {
		revokedIDs = append(revokedIDs, id)
	}
	return revokedIDs, err
}

func (p *identityEvidencePass) withholdSiblings(id string) error {
	var cursor []byte
	for {
		err := p.step(func(rev storage.TopicRevision) error {
			batch := new(leveldb.Batch)
			next, count, err := p.w.appendRevokedSiblings(p.ctx, batch, id, "", cursor, true)
			if err != nil {
				return err
			}
			if err := p.ctx.Err(); err != nil {
				return err
			}
			if err := p.w.commit(rev, batch); err != nil {
				return err
			}
			cursor = next
			p.result.SiblingsWithheld += count
			return nil
		})
		if err != nil || cursor == nil {
			return err
		}
	}
}

func (p *identityEvidencePass) refuse(op *transaction.Outpoint, pending bool) error {
	return p.step(func(rev storage.TopicRevision) error {
		code, _, err := p.w.readWithheld(identityEvidenceSuffix(op.Txid, op.Index))
		if err != nil {
			return err
		}
		batch := new(leveldb.Batch)
		if code != identityNotIdentity {
			if err := p.w.appendWithhold(batch, op, identityNotIdentity, false); err != nil {
				return err
			}
		}
		if err := p.w.commitPassRefusal(p.ctx, rev, batch, op, pending); err != nil {
			return err
		}
		if pending {
			p.result.PendingResolved++
		}
		p.result.NotIdentity++
		return nil
	})
}

func (p *identityEvidencePass) markUnresolved(rev storage.TopicRevision, suffix string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if _, counted := p.unresolved[suffix]; counted {
		return nil
	}
	boots, err := p.w.commitUnresolved(rev, suffix)
	if err == nil {
		p.unresolved[suffix] = struct{}{}
		p.result.Unresolved++
		if boots >= identityPermanentBoots {
			p.result.PermanentlyUnresolved++
		}
	}
	return err
}

func (p *identityEvidencePass) clearResolved(key, _ []byte) error {
	_, suffix, ok := parseIdentityMarkKey(string(key))
	if _, unresolved := p.unresolved[suffix]; !ok || unresolved {
		return p.ctx.Err()
	}
	return p.step(func(rev storage.TopicRevision) error {
		return p.w.clearPassUnresolved(rev, suffix)
	})
}

type identityPassRestore struct {
	op   *transaction.Outpoint
	rows []string
}

// repairRestoredRows reconciles already-withheld pairs found by the rvo walk.
// Scan each serving prefix once because a rollback can leave a v1 or serving
// row without either an item or a reverse row.
func (p *identityEvidencePass) repairRestoredRows() error {
	if len(p.restored) == 0 {
		return nil
	}
	for _, prefix := range []string{
		identityItemPrefix, identityReversePrefix, identityKeyIndexPrefix, identityCertIndexPrefix,
		identityBigPrefix, identityHandlePrefix, identityV2Prefix + "ord:", identityV2Prefix + "sub:",
		identityV2Prefix + "crt:", identityV2Prefix + "ser:", identityV2Prefix + "att:",
	} {
		if err := scanPrefix(p.w.db, []byte(prefix), p.collectRestoredRow); err != nil {
			return err
		}
	}
	for _, restore := range p.restored {
		if len(restore.rows) == 0 {
			continue
		}
		if err := p.step(func(rev storage.TopicRevision) error {
			return p.w.commitPassRestoredWithhold(rev, restore.op, restore.rows)
		}); err != nil {
			return err
		}
		p.result.SiblingsWithheld++
	}
	return nil
}

func (p *identityEvidencePass) collectRestoredRow(key, _ []byte) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	row := string(key)
	// Serving keys end in a 64-character txid, colon and vout.
	start := strings.LastIndexByte(row, ':') - 64
	if start <= 0 || row[start-1] != ':' {
		return nil
	}
	suffix := row[start:]
	if restore := p.restored[suffix]; restore != nil &&
		(row == identityReversePrefix+suffix || isIdentityServingKey(row, suffix)) {
		restore.rows = append(restore.rows, row)
	}
	return nil
}
