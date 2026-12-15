package feeds

import (
	"encoding/json"
	"testing"
)

func TestHeartbeatPrivatePeersFollowsSourceAndOmitsEmpty(t *testing.T) {
	pub, store, _ := testPublisher(t)
	sources := HeartbeatSources{
		HeightFn: func() uint32 { return 1 },
		PeersFn:  func() int { return 0 },
		TopicsFn: func() map[string]int { return nil },
	}
	pub.publishHeartbeat(300, sources)
	sources.PrivatePeersFn = func() []string {
		return []string{"0123456789abcdef0123456789abcdef"}
	}
	pub.publishHeartbeat(300, sources)

	envs, err := store.QueryByTopic("mesh:heartbeat", 10)
	if err != nil || len(envs) != 2 {
		t.Fatalf("heartbeats: count=%d error=%v", len(envs), err)
	}
	with, without := 0, 0
	for _, env := range envs {
		var payload map[string]any
		if err := json.Unmarshal([]byte(env.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if peers, ok := payload["private_peers"].([]any); ok && len(peers) == 1 {
			with++
		} else if _, present := payload["private_peers"]; !present {
			without++
		}
	}
	if with != 1 || without != 1 {
		t.Fatalf("private_peers counts: with=%d without=%d", with, without)
	}
}
