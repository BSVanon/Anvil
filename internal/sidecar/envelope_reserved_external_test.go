package sidecar_test

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// Item 5 (review N3): the node's own tracked-tip publications are reserved.
func TestNodeTipTopicIsReserved(t *testing.T) {
	if !sidecar.IsSystemEnvelopeTopic(ordtrack.TipTopic) {
		t.Fatalf("%s must not be bindable", ordtrack.TipTopic)
	}
}
