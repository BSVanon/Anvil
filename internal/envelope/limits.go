package envelope

import "fmt"

// CheckLimits reports the store's fixed refusal of env, which depends on env
// and the store's configuration alone: a durable payload over the durable
// size, or an ephemeral TTL over the ephemeral maximum. Ingest applies it; a
// caller may apply it first to refuse before any other work.
func (s *Store) CheckLimits(env *Envelope) error {
	if env.Durable {
		if len(env.Payload) > s.maxDurableSize {
			return fmt.Errorf("payload %d bytes exceeds max %d", len(env.Payload), s.maxDurableSize)
		}
		return nil
	}
	if env.TTL > s.maxEphemeralTTL {
		return fmt.Errorf("TTL %d exceeds max %d", env.TTL, s.maxEphemeralTTL)
	}
	return nil
}
