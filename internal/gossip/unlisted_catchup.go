package gossip

import "github.com/BSVanon/Anvil/internal/envelope"

// queryCatchUpEnvelopes preserves the ordinary single bounded store query
// unless local unlisted routing must remove heartbeats for an open peer. In
// that active case it refills from successive bounded pages so non-heartbeat
// traffic keeps the requested page capacity.
func (m *Manager) queryCatchUpEnvelopes(topic string, limit int, after envelope.PageCursor, requester string) []*envelope.Envelope {
	queryLimit := limit + 1
	if !m.Unlisted() || m.allowlist.isMember(requester) {
		results, _ := m.store.QueryPublicTopicPrefix(topic, queryLimit, after)
		return results
	}

	results := make([]*envelope.Envelope, 0, queryLimit)
	cursor := after
	for len(results) < queryLimit {
		remaining := queryLimit - len(results)
		batch, _ := m.store.QueryPublicTopicPrefix(topic, remaining, cursor)
		if len(batch) == 0 {
			break
		}
		for _, env := range batch {
			if env.Topic != "mesh:heartbeat" {
				results = append(results, env)
			}
		}
		if len(batch) < remaining {
			break
		}
		next := envelope.CursorFor(batch[len(batch)-1])
		if next == cursor {
			break
		}
		cursor = next
	}
	return results
}
