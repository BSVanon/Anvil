package gossip

// Message handlers and SHIP sync for the gossip manager.
// Split from manager.go for file size discipline.

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

const (
	maxPeerInterestPrefixes    = 256
	maxPeerInterestPrefixBytes = 128
)

var errPeerInterestsLimit = errors.New("peer interests exceed limits")

// onSHIPSync handles SHIP registrations received from a peer.
// Uses full-replace semantics: for each domain in the incoming sync,
// the new entry replaces any existing entry for that domain+topic.
// This ensures restarts and reconnects fully refresh the directory.
func (m *Manager) onSHIPSync(senderPK string, raw json.RawMessage) error {
	if m.overlayDir == nil || m.isClassPeer(senderPK) {
		return nil
	}
	if !m.allowPeerSHIPSync(senderPK) {
		return nil
	}
	var sp SHIPSyncPayload
	if err := json.Unmarshal(raw, &sp); err != nil {
		return nil
	}
	m.shipReceived.Add(1)
	added, forward := m.storeAndSelectSHIP(sp.Peers, m.originForPeer(senderPK))
	if added > 0 {
		m.logger.Info("SHIP sync received", "from", truncate(senderPK), "added", added)
	}
	if len(forward) > 0 {
		m.forwardSHIPToAll(senderPK, SHIPSyncPayload{Peers: forward})
	}
	return nil
}

// handleMessage processes an incoming mesh message from an authenticated peer.
func (m *Manager) handleMessage(senderPKHex string, senderPK *ec.PublicKey, payload []byte) error {
	// Exact-socket admission is the application boundary. A temporary map key,
	// duplicate loser, refused identity, or bond-rejected socket cannot dispatch
	// any message type, including private-home control frames.
	if _, ok := m.admittedPeer(senderPKHex); !ok {
		return errPeerRefused
	}
	msg, err := Decode(payload)
	if err != nil {
		m.logger.Warn("invalid mesh message", "error", err)
		return nil
	}
	if m.isClassPeer(senderPKHex) && classApplicationMessage(msg.Type) && !m.takeClassApplicationFrame(senderPKHex) {
		return nil
	}
	if !m.allowClassReceive(senderPKHex, msg.Type) {
		return nil
	}

	switch msg.Type {
	case MsgData:
		_, err := m.onDataAfterClassRate(senderPKHex, msg.Data, true)
		return err
	case MsgTopics:
		return m.onTopics(senderPKHex, msg.Data)
	case MsgDataRequest:
		return m.onDataRequest(senderPKHex, senderPK, msg.Data)
	case MsgDataResponse:
		return m.onDataResponseAfterClassRate(senderPKHex, senderPK, msg.Data)
	case MsgSHIPSync:
		return m.onSHIPSync(senderPKHex, msg.Data)
	case MsgSlashWarning:
		return m.onSlashWarning(senderPKHex, msg.Data)
	case MsgTxAnnounce, MsgTxRequest, MsgTxResponse:
		// Deprecated: tx relay messages accepted but not processed.
		// Mempool-era feature, no longer relevant post-Teranode.
		return nil
	case MsgForward:
		return m.onMsgForward(senderPKHex, msg.Data)
	case MsgACMEChallenge:
		return m.onACMEChallenge(senderPKHex, msg.Data)
	case MsgHomeClaim:
		return m.onHomeClaim(senderPKHex, msg.Data)
	case MsgHomeRevoke:
		return m.onHomeRevoke(senderPKHex, msg.Data)
	case MsgHomeAck:
		return m.onHomeAck(senderPKHex, msg.Data)
	case MsgHomeStatus:
		return m.onHomeStatus(senderPKHex, msg.Data)
	case MsgHomeCopy:
		return m.onHomeCopy(senderPKHex, msg.Data)
	case MsgHomeCopyAck:
		return m.onHomeCopyAck(senderPKHex, msg.Data)
	default:
		m.logger.Debug("unknown mesh message type", "type", msg.Type)
	}
	return nil
}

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
		m.logger.Debug("class envelope dropped", "peer", truncate(senderPK), "topic", env.Topic)
		return dataOffTopic, nil
	}
	origin := m.originForPeer(senderPK)

	// A future-dated envelope is refused before it is marked seen, so the same
	// envelope is accepted once its time has come.
	if m.store != nil && m.store.FutureDated(env.Timestamp) {
		m.logger.Debug("envelope dated in the future dropped", "peer", truncate(senderPK), "topic", env.Topic)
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
		m.logger.Debug("envelope signature invalid", "topic", env.Topic, "error", err)
		return dataRejected, nil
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
			m.logger.Warn("envelope store fault, envelope not taken", "topic", env.Topic, "error", err)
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
		if errors.Is(err, envelope.ErrFutureTimestamp) {
			// Dated past the allowed skew: dropped like any other refused
			// envelope, so it is neither delivered nor forwarded.
			m.logger.Debug("envelope dated in the future dropped", "peer", truncate(senderPK), "topic", env.Topic)
			if presenceLocked {
				m.presenceMu.RUnlock()
			}
			return dataRejected, nil
		} else if err != nil {
			m.logger.Warn("envelope store error", "error", err)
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

// evictSeenLocked trims m.seen back to maxSeen/2 once it has reached
// maxSeen, amortizing the cost of the dedup set's otherwise-unbounded
// growth. Callers must hold seenMu and must already have inserted the key
// they just saw — map iteration order is unspecified, so (as before this
// was extracted from onData) the just-inserted key is not specially
// protected from eviction. onSlashWarning routes its own m.seen insert
// through this same path (it previously inserted with no bound at all,
// letting an attacker grow m.seen past maxSeen by varying each warning's
// timestamp) so every m.seen writer shares one bounded insert-and-evict
// path, the way onMsgForward/finishForwardSeen already share
// evictMsgSeenLocked for m.msgSeen.
func (m *Manager) evictSeenLocked() {
	if len(m.seen) < m.maxSeen {
		return
	}
	count := 0
	for k := range m.seen {
		delete(m.seen, k)
		m.IncrDedupEviction()
		count++
		if count >= m.maxSeen/2 {
			break
		}
	}
}

// onTopics handles a peer's interest declaration.
func (m *Manager) onTopics(senderPK string, raw json.RawMessage) error {
	var tp TopicsPayload
	if err := json.Unmarshal(raw, &tp); err != nil {
		return nil
	}
	if len(tp.Prefixes) > maxPeerInterestPrefixes {
		return errPeerInterestsLimit
	}
	for _, prefix := range tp.Prefixes {
		if len(prefix) > maxPeerInterestPrefixBytes {
			return errPeerInterestsLimit
		}
	}
	m.mu.Lock()
	m.interests[senderPK] = tp.Prefixes
	m.mu.Unlock()
	m.setPeerPrivacyAnnouncement(senderPK, tp.Unlisted, tp.Census)
	m.logger.Debug("peer interests updated", "peer", truncate(senderPK), "prefixes", tp.Prefixes)
	return nil
}

// dropPrivate returns envs with all Private envelopes removed. Private
// envelopes are read-gated to authenticated HTTP callers only and are never
// served over the mesh pull, so the sealed blob and its metadata never leave
// this node to a pulling peer. Filters in place (reuses the backing array).
func dropPrivate(envs []*envelope.Envelope) []*envelope.Envelope {
	kept := envs[:0]
	for _, env := range envs {
		if !env.Private {
			kept = append(kept, env)
		}
	}
	return kept
}

// visiblePage takes an envelope set, drops Private envelopes, applies the
// compound backward-pagination cursor, and returns one stable newest-first
// page. It remains as the small in-memory pagination oracle used by tests; the
// request path reads the bounded public store index directly.
func visiblePage(all []*envelope.Envelope, limit int, after envelope.PageCursor) (page []*envelope.Envelope, hasMore bool) {
	all = dropPrivate(all)
	sort.Slice(all, func(i, j int) bool {
		if all[i].Timestamp != all[j].Timestamp {
			return all[i].Timestamp > all[j].Timestamp
		}
		return envelope.CursorFor(all[i]).ID < envelope.CursorFor(all[j]).ID
	})
	if after.ID != "" {
		filtered := all[:0]
		for _, e := range all {
			cursor := envelope.CursorFor(e)
			if e.Timestamp < after.Timestamp || (e.Timestamp == after.Timestamp && cursor.ID > after.ID) {
				filtered = append(filtered, e)
			}
		}
		all = filtered
	}
	if limit > 0 && len(all) > limit {
		return all[:limit], true
	}
	return all, false
}

// onDataRequest handles a pull-based catch-up query.
func (m *Manager) onDataRequest(senderPKHex string, senderPK *ec.PublicKey, raw json.RawMessage) error {
	if !m.allowPeerMessage(senderPKHex) {
		m.logger.Debug("peer rate-limited, dropping data request", "peer", truncate(senderPKHex))
		return nil
	}

	var req DataRequestPayload
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}

	if m.store == nil {
		return nil
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		limit = 100
	}

	after := envelope.PageCursor{}
	if req.Cursor != nil {
		after = *req.Cursor
	} else if req.Since > 0 {
		// Compatibility with timestamp-only peers. New peers always send the
		// compound cursor below, which is required to cross equal timestamps.
		after = envelope.PageCursor{Timestamp: req.Since, ID: strings.Repeat("f", 32)}
	}
	if class, ok := m.classForIdentity(senderPKHex); ok && !classMaySendTopicPrefix(class, req.Topic) {
		return nil
	}
	results, continuation := m.queryCatchUpPage(req.Topic, limit, after, senderPKHex)
	hasMore := len(results) > limit
	if hasMore {
		results = results[:limit]
	}
	var nextCursor *envelope.PageCursor
	if hasMore && len(results) > 0 {
		cursor := envelope.CursorFor(results[len(results)-1])
		nextCursor = &cursor
	}
	if continuation != nil {
		hasMore = true
		nextCursor = continuation
	}

	resp, err := Encode(MsgDataResponse, DataResponsePayload{
		Topic:      req.Topic,
		Envelopes:  results,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	})
	if err != nil {
		return err
	}

	if peer, ok := m.admittedPeer(senderPKHex); ok && m.allowPeerSend(senderPKHex, sendCatchUpResponse) {
		return m.sendApplication(senderPKHex, sendCatchUpResponse, peer.peer, senderPK, resp)
	}
	return nil
}
