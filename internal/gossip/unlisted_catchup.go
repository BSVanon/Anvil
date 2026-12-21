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
	resolved, ok := m.resolveCatchUpCursor(requester, topic, after)
	if !ok {
		return nil, nil
	}
	queryLimit := limit + 1
	destination, class := m.destinationForPeer(requester)
	allowMembersOnly := destination == destinationMember || destination == destinationPrivateClass
	includeHeartbeat := !m.Unlisted() || m.allowlist.isMember(requester)
	results := make([]*envelope.Envelope, 0, queryLimit)
	cursor := resolved
	for page := 0; page < maxCatchUpCandidatePages && len(results) < queryLimit; page++ {
		batch, _ := m.store.QueryGossipTopicPrefix(topic, catchUpCandidatePageSize, cursor, allowMembersOnly, includeHeartbeat)
		if len(batch) == 0 {
			return results, nil
		}
		for _, env := range batch {
			if m.localServiceHeartbeatRestricted(env) {
				continue
			}
			floor := m.store.OriginFor(env).Floor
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
			return results, nil
		}
		next := envelope.CursorFor(batch[len(batch)-1])
		if next == cursor {
			return results, nil
		}
		cursor = next
	}
	if len(results) < queryLimit {
		return results, m.newCatchUpContinuation(requester, topic, cursor)
	}
	return results, nil
}
