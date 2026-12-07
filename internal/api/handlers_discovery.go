package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// TopicInfo is the response for GET /topics/{topic} — everything a developer
// or agent needs to understand and use a topic.
type TopicInfo struct {
	Topic       string          `json:"topic"`
	Count       int             `json:"count"`                  // total envelopes
	LastUpdated int64           `json:"last_updated,omitempty"` // newest envelope timestamp
	Metadata    json.RawMessage `json:"metadata,omitempty"`     // from meta:<topic> envelope
	Publisher   string          `json:"publisher,omitempty"`    // the topic rule-setter (pinned signer), if any
	Price       int             `json:"price,omitempty"`        // sats, from monetization or node default
	Demand      int             `json:"demand,omitempty"`       // subscriber + query count (from heartbeat demand map)
}

// handleListTopics handles GET /topics — list all known topics with summary info.
func (s *Server) handleListTopics(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "envelope store not configured")
		return
	}

	// Unauthenticated callers get PUBLIC-only summaries — private envelopes
	// contribute no count/timestamp and wholly-private topics don't appear, so
	// no private-history metadata leaks even for a topic whose latest envelope
	// is public. Authenticated callers see the full aggregate.
	isAuthed := s.isAuthed(r)
	var topicCounts map[string]int
	var latestTimes map[string]int64
	if isAuthed {
		topicCounts = s.envelopeStore.Topics()
		latestTimes = s.envelopeStore.LatestByTopic()
	} else {
		topicCounts, latestTimes = s.publicTopicSummary()
	}

	var topics []TopicInfo
	for topic, count := range topicCounts {
		// Skip internal meta: and identity: topics from the listing —
		// they're metadata, not data topics.
		if strings.HasPrefix(topic, "meta:") || strings.HasPrefix(topic, "identity:") {
			continue
		}

		info := TopicInfo{
			Topic:       topic,
			Count:       count,
			LastUpdated: latestTimes[topic],
		}

		// Enrich with metadata if available (private meta: hidden from unauthed).
		s.enrichTopicInfo(&info, isAuthed)

		topics = append(topics, info)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"topics": topics,
		"count":  len(topics),
	})
}

// handleGetTopic handles GET /topics/{topic} — detailed info about a single topic.
func (s *Server) handleGetTopic(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "envelope store not configured")
		return
	}

	topic := r.PathValue("topic")
	if topic == "" {
		writeError(w, http.StatusBadRequest, "topic required")
		return
	}

	isAuthed := s.isAuthed(r)

	var envs []*envelope.Envelope
	count := 0
	var lastUpdated int64
	if isAuthed {
		envs, _ = s.envelopeStore.QueryExactTopicAll(topic, 0)
		count = len(envs)
		if count > 0 {
			lastUpdated = envs[0].Timestamp
		}
	} else {
		counts, latest := s.publicTopicSummary()
		count = counts[topic]
		lastUpdated = latest[topic]
		envs, _ = s.queryPublicEnvelopes(topic, 1, 0)
	}
	if count == 0 {
		writeError(w, http.StatusNotFound, "topic not found")
		return
	}

	info := TopicInfo{
		Topic:       topic,
		Count:       count,
		LastUpdated: lastUpdated,
	}

	if len(envs) > 0 {
		info.Publisher = envs[0].Pubkey
	}
	// A topic's price and rule-setter are the pinned ones (the same record the
	// 402 reads), not the newest envelope's. An anonymous caller sees them only
	// once the pinned signer has a stored public envelope on the topic: until
	// then the pin is operator state nobody published, and the answer is
	// exactly the no-pin one.
	if setter := s.envelopeStore.TopicRuleSetter(topic); setter != "" && s.mayShowRuleSetter(topic, setter, isAuthed) {
		info.Publisher = setter
		if rule := s.envelopeStore.TopicRule(topic); rule != nil {
			info.Price = rule.PriceSats
		}
	}

	// Enrich with metadata if available (private meta: hidden from unauthed).
	s.enrichTopicInfo(&info, isAuthed)

	// Include demand from gossip manager.
	if s.gossipMgr != nil {
		info.Demand = s.gossipMgr.TopicDemand(topic)
	}

	// Include publisher identity if available (private identity: hidden from unauthed).
	var identity json.RawMessage
	if info.Publisher != "" {
		if idEnv := s.latestVisibleEnvelope("identity:"+info.Publisher, isAuthed); idEnv != nil {
			raw := json.RawMessage(idEnv.Payload)
			if json.Valid(raw) {
				identity = raw
			}
		}
	}

	result := map[string]interface{}{
		"topic": info,
	}
	if identity != nil {
		result["publisher_identity"] = identity
	}

	writeJSON(w, http.StatusOK, result)
}

// enrichTopicInfo fills metadata from the meta:<topic> envelope if it exists.
// For unauthenticated callers a private meta: envelope is skipped so it can't
// leak (the payload is private data on a meta: topic).
func (s *Server) enrichTopicInfo(info *TopicInfo, isAuthed bool) {
	if env := s.latestVisibleEnvelope("meta:"+info.Topic, isAuthed); env != nil {
		raw := json.RawMessage(env.Payload)
		if json.Valid(raw) {
			info.Metadata = raw
		}
	}
}

// handleGetIdentity handles GET /identity/{pubkey} — returns the identity
// envelope for a publisher if one exists.
func (s *Server) handleGetIdentity(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "envelope store not configured")
		return
	}

	pubkey := r.PathValue("pubkey")
	if pubkey == "" || len(pubkey) != 66 {
		writeError(w, http.StatusBadRequest, "pubkey must be 66-char compressed hex")
		return
	}
	// A private identity: envelope is hidden from unauthenticated callers
	// (returns the same 404 as no identity).
	env := s.latestVisibleEnvelope("identity:"+pubkey, s.isAuthed(r))
	if env == nil {
		writeError(w, http.StatusNotFound, "no identity published for this pubkey")
		return
	}

	raw := json.RawMessage(env.Payload)
	if !json.Valid(raw) {
		writeError(w, http.StatusInternalServerError, "identity payload is not valid JSON")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"pubkey":   pubkey,
		"identity": raw,
	})
}

// mayShowRuleSetter reports whether the pinned signer may be named in
// discovery: always to an operator, otherwise only when that signer has a
// stored public envelope on the topic.
func (s *Server) mayShowRuleSetter(topic, setter string, isAuthed bool) bool {
	if isAuthed {
		return true
	}
	found, err := s.scanPublicByPubkey(topic, 1, 0, map[string]struct{}{strings.ToLower(setter): {}})
	return err == nil && len(found) > 0
}
