package gossip

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// EnvelopeFilter is the local registry's narrow admission hook.
type EnvelopeFilter interface {
	EnvelopeTopicBound(string) bool
	BoundEnvelopeTopics() []string
	EnvelopeCapacityFree(string) bool
	AdmitEnvelope(context.Context, string, func() ([]byte, error)) error
}

func (m *Manager) envelopeTopicBound(topic string) bool {
	return m.envelopeFilter != nil && m.envelopeFilter.EnvelopeTopicBound(topic)
}

func (m *Manager) hasEnvelopeBindings() bool {
	return m.envelopeFilter != nil && len(m.envelopeFilter.BoundEnvelopeTopics()) != 0
}

// filterAtCapacity reports a local concurrency refusal, which is not an
// outage of the side-car.
func filterAtCapacity(err error) bool {
	var capacity interface{ LocalCapacity() bool }
	return errors.As(err, &capacity) && capacity.LocalCapacity()
}

// allowPeerEnvelope asks a bound topic's filter about a validated envelope
// from identity. A refusal for local capacity schedules a recovery
// reconnect of that peer. An envelope too large for the filter request is
// refused for good and asks nothing.
func (m *Manager) allowPeerEnvelope(env *envelope.Envelope, identity string) bool {
	if !m.envelopeTopicBound(env.Topic) {
		return true
	}
	if !env.FitsFilterRequest() {
		return false
	}
	if m.store != nil {
		// Already admitted and stored: a repeated page does not ask again.
		if _, stored := m.store.StoredOriginFor(env); stored {
			return true
		}
	}
	err := m.envelopeFilter.AdmitEnvelope(m.lifecycleCtx, env.Topic, env.MarshalForFilter)
	if filterAtCapacity(err) {
		m.noteEnvelopeCapacity(identity, env.Topic)
	}
	return err == nil
}
