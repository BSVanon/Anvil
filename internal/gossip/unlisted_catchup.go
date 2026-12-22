package gossip

import (
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/withheld"
)

// At most 64 bounded index pages are examined for a response. With the wire
// limit of 100, each store query inspects at most 133 durable and 133 in-memory
// entries, so one request performs no more than 17,024 candidate visits.
// Origin and unlisted filtering use dedicated indexes; the refill is needed
// only for class topic denies within an otherwise allowed request prefix.
const maxCatchUpCandidatePages = 64
const catchUpCandidatePageSize = 101

func (m *Manager) queryCatchUpEnvelopes(topic string, limit int, after envelope.PageCursor, requester string) []*envelope.Envelope {
	results, _ := m.queryCatchUpPage(topic, limit, after, requester)
	return results
}

func (m *Manager) queryCatchUpPage(topic string, limit int, after envelope.PageCursor, requester string) ([]*envelope.Envelope, *envelope.PageCursor) {
	page, next, _ := m.queryCatchUpPageChecked(topic, limit, after, requester, false)
	return page, next
}

// queryCatchUpPageChecked reports a store read error. With checked set (a
// bound topic), a failed row or origin read is an error rather than a
// shorter page, and a row of uncertain origin is still withheld.
func (m *Manager) queryCatchUpPageChecked(topic string, limit int, after envelope.PageCursor, requester string, checked bool) ([]*envelope.Envelope, *envelope.PageCursor, error) {
	resolved, ok := m.resolveCatchUpCursor(requester, topic, after)
	if !ok {
		return nil, nil, nil
	}
	queryLimit := limit + 1
	destination, class := m.destinationForPeer(requester)
	allowMembersOnly := destination == destinationMember || destination == destinationPrivateClass
	includeHeartbeat := !m.Unlisted() || m.allowlist.isMember(requester)
	results := make([]*envelope.Envelope, 0, queryLimit)
	cursor := resolved
	query := m.store.QueryGossipTopicPrefix
	if checked {
		query = m.store.QueryGossipTopicPrefixChecked
	}
	for page := 0; page < maxCatchUpCandidatePages && len(results) < queryLimit; page++ {
		batch, err := query(topic, catchUpCandidatePageSize, cursor, allowMembersOnly, includeHeartbeat)
		if err != nil || len(batch) == 0 {
			return results, nil, err
		}
		for _, env := range batch {
			if m.localServiceHeartbeatRestricted(env) {
				continue
			}
			var origin envelope.Origin
			if checked {
				var err error
				if origin, _, err = m.store.StoredOriginForChecked(env); err != nil {
					return results, nil, err
				}
			} else {
				origin = m.store.OriginFor(env)
			}
			floor := origin.Floor
			if allowEnvelopeEgress(floor, destination, class, env.Topic) {
				results = append(results, env)
				if len(results) == queryLimit {
					break
				}
			} else {
				withheld.Increment(withheld.EnvelopePull)
			}
		}
		if len(batch) < catchUpCandidatePageSize {
			return results, nil, nil
		}
		next := envelope.CursorFor(batch[len(batch)-1])
		if next == cursor {
			return results, nil, nil
		}
		cursor = next
	}
	if len(results) < queryLimit {
		return results, m.newCatchUpContinuation(requester, topic, cursor), nil
	}
	return results, nil, nil
}
