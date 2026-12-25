package sidecar

import "github.com/BSVanon/Anvil/internal/chainnet"

// ReservedEnvelopeTopicMessage is the fixed refusal of an envelope binding
// that names a reserved or internal topic.
const ReservedEnvelopeTopicMessage = "envelope_topics cannot name a reserved or internal topic"

// IsSystemEnvelopeTopic reports whether the daemon uses this envelope topic
// internally: the mesh's own topics and the node's own publications, such
// as the tracked-tip feed. None of them can be bound to a filter.
func IsSystemEnvelopeTopic(topic string) bool {
	switch topic {
	case "mesh:heartbeat", "mesh:blocks", "anvil:catalog", "ordtip:v1":
		return true
	default:
		return topic == chainnet.Active().DefaultTopic
	}
}
