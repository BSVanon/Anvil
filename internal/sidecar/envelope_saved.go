package sidecar

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// HeldEnvelopeTopics names the envelope topics refused retryably, without
// asking any side-car, because their filter is not usable. All means every
// data topic is held: the side-car state and its marker are both unreadable.
type HeldEnvelopeTopics struct {
	Topics []string
	All    bool
}

func (s stateFile) envelopeTopics() []string {
	return sortedTopics(decisionBindingNames(s.Entries)[envelopeBinding])
}

// heldEnvelopeTopics reads which topics to hold after the state at path
// failed to load. The marker names them. A marker that cannot be read, or
// that is missing although state existed, holds every data topic.
func heldEnvelopeTopics(path string) ([]string, bool) {
	topics, present, ok := readStateMarker(path)
	if present {
		return topics, !ok
	}
	_, err := os.Lstat(path)
	return nil, !errors.Is(err, os.ErrNotExist) || previouslyMigrated(filepath.Dir(path))
}

func (r *Registry) holdsAllEnvelopeTopics(topic string) bool {
	return r != nil && r.heldAllEnvelopes.Load() && validEnvelopeTopicName(topic)
}

// HeldEnvelopeTopics reports the envelope topics held without a usable
// side-car, such as saved bindings kept after the state failed to load.
func (r *Registry) HeldEnvelopeTopics() HeldEnvelopeTopics {
	if r == nil {
		return HeldEnvelopeTopics{}
	}
	held := HeldEnvelopeTopics{All: r.heldAllEnvelopes.Load()}
	if snapshot := r.bindings.Load(); snapshot != nil {
		for topic, binding := range snapshot[envelopeBinding] {
			if binding.service == nil {
				held.Topics = append(held.Topics, topic)
			}
		}
	}
	slices.Sort(held.Topics)
	return held
}

// OfflineHeldEnvelopeTopics is what a daemon starting on dataDir would hold.
func OfflineHeldEnvelopeTopics(dataDir string) HeldEnvelopeTopics {
	if OfflineStateCode(dataDir) == "" {
		return HeldEnvelopeTopics{}
	}
	topics, all := heldEnvelopeTopics(filepath.Join(dataDir, stateFileName))
	return HeldEnvelopeTopics{Topics: topics, All: all}
}

func validEnvelopeTopicName(name string) bool {
	return name != "" && !IsSystemEnvelopeTopic(name)
}
