package v3engine

import (
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
)

type builtinIndexState struct {
	store       *storage.Storage
	fallbackDir string
	topics      map[string]*atomic.Bool
}

func newBuiltinIndexState(store *storage.Storage, fallbackDir string, registry *health.Registry) *builtinIndexState {
	state := &builtinIndexState{store: store, fallbackDir: fallbackDir, topics: make(map[string]*atomic.Bool)}
	anyIncomplete := false
	for _, topic := range ReservedTopicNames() {
		if !strings.HasPrefix(topic, "tm_") {
			continue
		}
		marked, err := store.LookupIndexIncomplete(topic, fallbackDir)
		incomplete := new(atomic.Bool)
		incomplete.Store(marked || err != nil)
		state.topics[topic] = incomplete
		anyIncomplete = anyIncomplete || incomplete.Load()
	}
	registry.SetLookupIndexIncomplete(anyIncomplete)
	return state
}

func (s *builtinIndexState) incomplete(topic string) bool {
	if s == nil {
		return false
	}
	marker := s.topics[topic]
	return marker != nil && marker.Load()
}

func (s *builtinIndexState) mark(topic string, registry *health.Registry) error {
	if s == nil {
		return nil
	}
	if marker := s.topics[topic]; marker != nil {
		marker.Store(true)
		registry.SetLookupIndexIncomplete(true)
		return s.store.MarkLookupIndexIncomplete(topic, s.fallbackDir)
	}
	return nil
}
