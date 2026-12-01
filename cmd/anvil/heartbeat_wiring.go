package main

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
)

// heartbeatTopicsFn returns the mesh-heartbeat TopicsFn wiring bound to a
// real envelope.Store. Heartbeats are local/public envelopes sent to every
// peer, so their topic names must be safe for public mesh egress.
func heartbeatTopicsFn(envStore *envelope.Store) func() map[string]int {
	return envStore.PublicGossipTopics
}

func heartbeatWithheldTopicsFn(envStore *envelope.Store) func() map[string]struct{} {
	return func() map[string]struct{} {
		withheld := envStore.PrivateOnlyTopics()
		publicGossip := envStore.PublicGossipTopics()
		for topic := range envStore.PublicTopics() {
			if _, ok := publicGossip[topic]; !ok {
				withheld[topic] = struct{}{}
			}
		}
		return withheld
	}
}

// mergePublicHeartbeatDemand deliberately does not merge demand carried by a
// protected heartbeat. Keeping it out of the shared map protects every later
// reader while preserving local and public-origin max semantics.
func mergePublicHeartbeatDemand(envStore *envelope.Store, manager *anvilgossip.Manager, env *envelope.Envelope) {
	if env == nil || env.Topic != "mesh:heartbeat" || envStore.OriginFor(env).Floor != envelope.EgressPublicOK {
		return
	}
	var heartbeat feeds.HeartbeatPayload
	if err := json.Unmarshal([]byte(env.Payload), &heartbeat); err == nil && len(heartbeat.Demand) > 0 {
		manager.MergeDemand(heartbeat.Demand)
	}
}
