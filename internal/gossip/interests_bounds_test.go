package gossip

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestOnTopicsRejectsOverLimitAndKeepsOldInterests(t *testing.T) {
	m := NewManager(ManagerConfig{})
	defer m.Stop()
	const sender = "peer"
	old := []string{"kept:"}
	m.interests[sender] = append([]string(nil), old...)

	tests := []struct {
		name     string
		prefixes []string
	}{
		{name: "too many prefixes", prefixes: make([]string, maxPeerInterestPrefixes+1)},
		{name: "prefix too large", prefixes: []string{strings.Repeat("x", maxPeerInterestPrefixBytes+1)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(TopicsPayload{Prefixes: test.prefixes})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.onTopics(sender, raw); !errors.Is(err, errPeerInterestsLimit) {
				t.Fatalf("onTopics() error = %v, want %v", err, errPeerInterestsLimit)
			}
			m.mu.RLock()
			got := append([]string(nil), m.interests[sender]...)
			m.mu.RUnlock()
			if len(got) != 1 || got[0] != old[0] {
				t.Fatalf("interests after refusal = %v, want %v", got, old)
			}
		})
	}
	allowed := make([]string, maxPeerInterestPrefixes)
	allowed[len(allowed)-1] = strings.Repeat("x", maxPeerInterestPrefixBytes)
	raw, err := json.Marshal(TopicsPayload{Prefixes: allowed})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.onTopics(sender, raw); err != nil {
		t.Fatalf("onTopics() at exact limits: %v", err)
	}
	m.mu.RLock()
	gotCount := len(m.interests[sender])
	m.mu.RUnlock()
	if gotCount != maxPeerInterestPrefixes {
		t.Fatalf("interests at exact limits = %d, want %d", gotCount, maxPeerInterestPrefixes)
	}
}
