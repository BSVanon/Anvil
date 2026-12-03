package api

import "github.com/BSVanon/Anvil/internal/envelope"

const heartbeatTopic = "mesh:heartbeat"

func (s *Server) publicEnvelopeAllowed(env *envelope.Envelope) bool {
	if env == nil {
		return false
	}
	if env.Topic == heartbeatTopic && s.envelopeStore != nil {
		return s.publicationPolicy.PublicEnvelopeAllowed(env, s.envelopeStore.OriginFor(env))
	}
	return s.publicationPolicy.PublicEnvelopeAllowed(env)
}

func (s *Server) queryPublicEnvelopes(topic string, limit int, newerThan int64) ([]*envelope.Envelope, error) {
	if topic != heartbeatTopic {
		return s.envelopeStore.QueryPublicExactTopic(topic, limit, newerThan)
	}
	if !s.publicationPolicy.HeartbeatIdentityFilteringActive() &&
		s.envelopeStore.PublicTopicHasOnlyPublicOrigins(heartbeatTopic) {
		envs, err := s.envelopeStore.QueryPublicExactTopic(topic, limit, newerThan)
		if err != nil {
			return nil, err
		}
		for _, env := range envs {
			if !s.publicationPolicy.PublicEnvelopeAllowed(env, envelope.OpenOrigin()) {
				return s.filterPublicEnvelopes(topic, limit, newerThan)
			}
		}
		return envs, nil
	}
	return s.filterPublicEnvelopes(topic, limit, newerThan)
}

func (s *Server) filterPublicEnvelopes(topic string, limit int, newerThan int64) ([]*envelope.Envelope, error) {
	envs, err := s.envelopeStore.QueryPublicExactTopic(topic, 0, newerThan)
	if err != nil {
		return nil, err
	}
	visible := envs[:0]
	for _, env := range envs {
		if s.publicEnvelopeAllowed(env) {
			visible = append(visible, env)
		}
	}
	if limit > 0 && len(visible) > limit {
		visible = visible[:limit]
	}
	return visible, nil
}

func (s *Server) publicEnvelopeSummary() (map[string]int, map[string]int64, int, int) {
	counts, latest := s.envelopeStore.PublicTopicSummary()
	if counts[heartbeatTopic] == 0 {
		return counts, latest, 0, 0
	}
	if !s.publicationPolicy.HeartbeatIdentityFilteringActive() &&
		s.envelopeStore.PublicTopicHasOnlyPublicOrigins(heartbeatTopic) {
		return counts, latest, 0, 0
	}
	heartbeats, err := s.envelopeStore.QueryPublicExactTopic(heartbeatTopic, 0, 0)
	if err != nil {
		delete(counts, heartbeatTopic)
		delete(latest, heartbeatTopic)
		return counts, latest, 0, 0
	}
	visibleCount := 0
	visibleLatest := int64(0)
	hiddenEphemeral, hiddenDurable := 0, 0
	for _, env := range heartbeats {
		if s.publicEnvelopeAllowed(env) {
			visibleCount++
			if env.Timestamp > visibleLatest {
				visibleLatest = env.Timestamp
			}
			continue
		}
		if env.Durable {
			hiddenDurable++
		} else {
			hiddenEphemeral++
		}
	}
	if visibleCount == 0 {
		delete(counts, heartbeatTopic)
		delete(latest, heartbeatTopic)
	} else {
		counts[heartbeatTopic] = visibleCount
		latest[heartbeatTopic] = visibleLatest
	}
	return counts, latest, hiddenEphemeral, hiddenDurable
}

func (s *Server) publicTopicSummary() (map[string]int, map[string]int64) {
	counts, latest, _, _ := s.publicEnvelopeSummary()
	return counts, latest
}

func (s *Server) publicTopics() map[string]int {
	counts, _ := s.publicTopicSummary()
	return counts
}
