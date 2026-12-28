package gossip

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// onData handles an incoming data envelope from a peer.
func (m *Manager) onData(senderPK string, raw json.RawMessage) error {
	if m.isClassPeer(senderPK) && !m.takeClassApplicationFrame(senderPK) {
		return nil
	}
	_, err := m.onDataAfterClassRate(senderPK, raw, true)
	return err
}

type dataDisposition uint8

const (
	dataRejected dataDisposition = iota
	dataAccepted
	dataOffTopic
	// dataStoreFault: this node's own store refused the envelope. Nothing was
	// stored, delivered, forwarded or marked seen, and the peer is not charged:
	// the rate token or class frame it took is given back, at most burst times
	// per peer per rolling minute (past that the charge stands).
	dataStoreFault
	// dataFiltered: a bound topic's filter did not admit the envelope. It
	// is not marked seen, so a later copy is asked again.
	dataFiltered
)

func (m *Manager) onDataAfterClassRate(senderPK string, raw json.RawMessage, countClass bool) (dataDisposition, error) {
	// Gossip rate limit — loose (30/s burst 100). Drop silently, don't slash.
	classPeer := m.isClassPeer(senderPK)
	if !classPeer && !m.allowPeerMessage(senderPK) {
		m.logger.Debug("peer rate-limited, dropping envelope", "peer", truncate(senderPK))
		return dataRejected, nil
	}

	env, err := envelope.UnmarshalEnvelope(raw)
	if err != nil {
		return dataRejected, nil
	}
	if classPeer && !m.classTopicAllowed(senderPK, env.Topic) {
		if countClass {
			m.recordClassOffTopic(senderPK)
		}
		m.logger.Debug("class envelope dropped", "peer", truncate(senderPK))
		return dataOffTopic, nil
	}
	origin := m.originForPeer(senderPK)

	// A future-dated envelope is refused before it is marked seen, so the same
	// envelope is accepted once its time has come.
	if m.store != nil && m.store.FutureDated(env.Timestamp) {
		m.logger.Debug("envelope dated in the future dropped", "peer", truncate(senderPK))
		return dataRejected, nil
	}
	pubkey := strings.ToLower(env.Pubkey)
	hash := envelope.HashEnvelope(env.Topic, pubkey, env.Payload, env.Timestamp)
	// Dedup: skip envelopes we've already processed (by full content hash).
	m.seenMu.Lock()
	if _, seen := m.seen[hash]; seen {
		m.seenMu.Unlock()
		m.IncrDuplicateArrival()
		return dataRejected, nil
	}
	m.seen[hash] = struct{}{}
	m.evictSeenLocked()
	m.seenMu.Unlock()

	if err := env.Validate(); err != nil {
		if !m.envelopeTopicBound(env.Topic) {
			m.logger.Debug("envelope signature invalid", "error_class", netguard.ErrorClass(err))
		}
		return dataRejected, nil
	}
	if !m.allowPeerEnvelope(env, senderPK) {
		m.seenMu.Lock()
		delete(m.seen, hash)
		m.seenMu.Unlock()
		return dataFiltered, nil
	}
	presenceLocked := env.Topic == "mesh:heartbeat"
	if presenceLocked {
		m.presenceMu.RLock()
		if m.refusesPresenceEnvelope(env) {
			m.presenceMu.RUnlock()
			return dataRejected, nil
		}
	}
	effectiveOrigin := origin
	if m.store != nil {
		err := m.store.IngestFrom(env, origin)
		if errors.Is(err, envelope.ErrStoreFault) {
			// Our own storage failed, not the peer's envelope: not delivered, not
			// forwarded, not counted against the peer, and not marked seen, so the
			// peer's retry or the next catch-up is processed.
			m.logger.Warn("envelope store fault, envelope not taken", "error_class", netguard.ErrorClass(err))
			m.seenMu.Lock()
			delete(m.seen, hash)
			m.seenMu.Unlock()
			if presenceLocked {
				m.presenceMu.RUnlock()
			}
			if !classPeer {
				m.refundPeerMessage(senderPK)
			} else if countClass {
				m.refundClassApplicationFrame(senderPK)
			}
			return dataStoreFault, nil
		}
		if classPeer && countClass {
			m.recordClassAccepted(senderPK)
		}
		if errors.Is(err, envelope.ErrFutureTimestamp) || errors.Is(err, envelope.ErrTopicTooLong) {
			// Dated past the allowed skew, or a topic over envelopes.max_topic_bytes:
			// dropped like any other refused envelope, so it is neither
			// delivered nor forwarded. The topic is not logged: it is the
			// peer's text and as long as the peer chose.
			m.logger.Debug("envelope refused at ingest dropped", "future_timestamp", errors.Is(err, envelope.ErrFutureTimestamp))
			if presenceLocked {
				m.presenceMu.RUnlock()
			}
			return dataRejected, nil
		} else if err != nil {
			m.logger.Warn("envelope store error", "error_class", netguard.ErrorClass(err))
		} else {
			effectiveOrigin = m.store.OriginFor(env)
			if env.Topic == "anvil:catalog" && env.Durable {
				// Catalog dedup: one entry per publisher, latest wins.
				m.store.DeduplicateDurable(env)
			}
		}
	} else if classPeer && countClass {
		m.recordClassAccepted(senderPK)
	}
	m.observePeerAdvert(env, effectiveOrigin.Floor)

	m.IncrReceived()

	if m.onEnvelope != nil {
		m.onEnvelope(env)
	}
	if presenceLocked {
		m.presenceMu.RUnlock()
	}

	if !env.NoGossip && !env.Private && !m.localServiceHeartbeatRestricted(env) {
		m.forwardToInterested(senderPK, env.Topic, raw, effectiveOrigin.Floor)
	}

	return dataAccepted, nil
}
