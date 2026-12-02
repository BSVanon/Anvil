package legacyshim

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

// BuiltinParsers returns compatibility parsers needed by built-in topics.
func BuiltinParsers() map[string]ScriptParser {
	return map[string]ScriptParser{
		topics.UHRPLookupServiceName: func(scriptBytes []byte) (json.RawMessage, error) {
			entry := topics.ParseUHRPOutput(scriptBytes)
			if entry == nil {
				return nil, nil
			}
			return marshalEntry(entry)
		},
	}
}

func marshalEntry(v interface{}) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("legacyshim: marshal entry: %w", err)
	}
	return b, nil
}

// BuiltinServiceTopics maps built-in lookup services to their topic.
func BuiltinServiceTopics() map[string][]string {
	return map[string][]string{
		topics.UHRPLookupServiceName:       {topics.UHRPTopicName},
		topics.UMPLookupServiceName:        {topics.UMPTopicName},
		topics.IdentityLookupServiceName:   {topics.IdentityTopicName},
		topics.KVStoreLookupServiceName:    {topics.KVStoreTopicName},
		topics.MessageBoxLookupServiceName: {topics.MessageBoxTopicName},
	}
}
