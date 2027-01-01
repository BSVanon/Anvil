package v3engine

import "github.com/BSVanon/Anvil/internal/overlay/topics"

func (c countingLookup) markDirty(topic string) error {
	marker, ok := c.inner.(dirtyLookup)
	if !ok {
		if topic == "" {
			topic = c.builtinTopic
		}
		return c.index.mark(topic, c.reg)
	}
	if c.builtinTopic == topics.IdentityTopicName {
		return marker.MarkDirty()
	}
	if topic == "" {
		if declared, ok := c.inner.(declaredLookup); ok {
			topic = declared.DeclaredManager()
		}
	}
	c.reg.SuggestDeclaredReindex(topic)
	return marker.MarkDirty()
}
