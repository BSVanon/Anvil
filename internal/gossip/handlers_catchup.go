package gossip

import (
	"encoding/json"
	"errors"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// onDataResponse handles catch-up response. Stores locally without re-gossiping
// and follows the last accepted envelope's compound cursor when more data exists.
func (m *Manager) onDataResponse(senderPKHex string, senderPK *ec.PublicKey, raw json.RawMessage) error {
	if m.isClassPeer(senderPKHex) && !m.takeClassApplicationFrame(senderPKHex) {
		return nil
	}
	return m.onDataResponseAfterClassRate(senderPKHex, senderPK, raw)
}

func (m *Manager) onDataResponseAfterClassRate(senderPKHex string, senderPK *ec.PublicKey, raw json.RawMessage) error {
	var resp DataResponsePayload
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil
	}
	if !m.classCatchUpWasRequested(senderPKHex, resp.Topic) {
		return nil
	}

	var lastValid *envelope.Envelope
	offTopic := false
	storeFault := false // this node's store refused an envelope: stop the page there
	// filteredLast is a class peer's row after lastValid that its filter refused.
	var filteredLast *envelope.Envelope
	origin := m.originForPeer(senderPKHex)
	for _, env := range resp.Envelopes {
		if env == nil {
			// A null entry is a malformed envelope: dropped like any envelope
			// that fails validation, with no cursor movement.
			continue
		}
		if m.isClassPeer(senderPKHex) {
			rawEnvelope, marshalErr := env.Marshal()
			if marshalErr == nil {
				disposition, _ := m.onDataAfterClassRate(senderPKHex, rawEnvelope, false)
				if disposition == dataStoreFault {
					storeFault = true
					break
				}
				if disposition == dataAccepted {
					lastValid, filteredLast = env, nil
				} else if disposition == dataFiltered {
					// Passed like a refused row, without class credit; a
					// recovery reconnect asks for it again.
					filteredLast = env
				} else if disposition == dataOffTopic {
					offTopic = true
				}
			}
			continue
		}
		if err := env.Validate(); err != nil {
			continue
		}
		if m.store != nil && m.store.FutureDated(env.Timestamp) {
			// Dropped like any refused envelope; it still advances the cursor.
			m.logger.Debug("catch-up envelope dated in the future dropped", "peer", truncate(senderPKHex))
			lastValid = env
			continue
		}
		if !m.allowPeerEnvelope(env, senderPKHex) {
			lastValid = env // passed like a refused row; recovery asks again
			continue
		}
		presenceLocked := env.Topic == "mesh:heartbeat"
		if presenceLocked {
			m.presenceMu.RLock()
			if m.refusesPresenceEnvelope(env) {
				m.presenceMu.RUnlock()
				continue
			}
		}
		effectiveOrigin := origin
		if m.store != nil {
			err := m.store.IngestFrom(env, origin)
			if errors.Is(err, envelope.ErrStoreFault) {
				// Our own fault: this envelope is not taken and the cursor does not
				// move past it. The next scheduled catch-up asks for it again.
				m.logger.Warn("catch-up envelope store fault, page stopped", "error_class", netguard.ErrorClass(err))
				if presenceLocked {
					m.presenceMu.RUnlock()
				}
				storeFault = true
				break
			}
			lastValid = env
			if errors.Is(err, envelope.ErrFutureTimestamp) {
				if presenceLocked {
					m.presenceMu.RUnlock()
				}
				continue
			} else if err == nil {
				effectiveOrigin = m.store.OriginFor(env)
				if env.Topic == "anvil:catalog" && env.Durable {
					m.store.DeduplicateDurable(env)
				}
			}
		} else {
			lastValid = env
		}
		m.observePeerAdvert(env, effectiveOrigin.Floor)
		if presenceLocked {
			m.presenceMu.RUnlock()
		}
	}
	if m.isClassPeer(senderPKHex) {
		if storeFault {
			m.refundClassApplicationFrame(senderPKHex) // the page's one frame
		}
		if lastValid != nil {
			m.recordClassAccepted(senderPKHex)
		} else if offTopic {
			m.recordClassOffTopic(senderPKHex)
		}
	}

	if resp.HasMore && !storeFault {
		next := resp.NextCursor
		if next == nil && filteredLast != nil {
			cursor := envelope.CursorFor(filteredLast)
			next = &cursor
		} else if next == nil && lastValid != nil {
			cursor := envelope.CursorFor(lastValid)
			next = &cursor
		}
		if next != nil {
			m.continueCatchUp(senderPKHex, senderPK, resp.Topic, *next)
		}
	}
	return nil
}

func (m *Manager) continueCatchUp(senderPKHex string, senderPK *ec.PublicKey, topic string, cursorValue envelope.PageCursor) {
	roundKey := m.catchUpRoundKey(senderPKHex, topic)
	m.mu.RLock()
	rounds := m.catchUpRounds[roundKey]
	m.mu.RUnlock()
	if rounds >= maxCatchUpRounds {
		m.IncrCatchupTruncated()
		return
	}
	m.mu.Lock()
	if m.catchUpRounds == nil {
		m.catchUpRounds = make(map[string]int)
	}
	m.catchUpRounds[roundKey] = rounds + 1
	m.mu.Unlock()

	request := dataRequestControl{
		Topic: topic, Since: cursorValue.Timestamp, Limit: 100, Cursor: &cursorValue,
	}
	if peer, ok := m.admittedPeer(senderPKHex); ok {
		_ = m.sendControl(peer.peer, senderPK, request)
	}
}
