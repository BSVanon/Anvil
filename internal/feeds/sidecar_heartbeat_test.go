package feeds

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestHeartbeatSidecarWireCompatibility(t *testing.T) {
	// The 3.9 heartbeat shape has no services field.
	type oldHeartbeat struct {
		Node           string          `json:"node"`
		Version        string          `json:"version"`
		Height         uint32          `json:"height"`
		Peers          int             `json:"peers"`
		Topics         []string        `json:"topics"`
		Demand         map[string]int  `json:"demand,omitempty"`
		UpstreamStatus *UpstreamStatus `json:"upstream_status,omitempty"`
		MeshURL        string          `json:"mesh_url,omitempty"`
		APIURL         string          `json:"api_url,omitempty"`
		PrivatePeers   []string        `json:"private_peers,omitempty"`
		Timestamp      int64           `json:"ts"`
	}
	for _, mode := range []string{"absent", "unadvertised", "listed", "protected"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			registry := sidecar.New(dir, nil)
			if mode != "absent" {
				e := sidecar.DefaultEntry("service", "http://127.0.0.1:12345")
				e.Advertise = mode != "unadvertised"
				require.NoError(t, registry.Add(e))
			}
			store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			key, err := ec.NewPrivateKey()
			require.NoError(t, err)
			var published *envelope.Envelope
			p := NewPublisher(key, store, func(env *envelope.Envelope) { published = env }, "node", "v3.10", slog.Default())
			p.publishHeartbeat(300, HeartbeatSources{
				HeightFn: func() uint32 { return 12 }, PeersFn: func() int { return 3 },
				TopicsFn: func() map[string]int { return map[string]int{"public": 1} },
				ServicesFn: func() []sidecar.Advertisement {
					if mode == "protected" {
						return nil
					}
					return registry.Advertisements(false)
				},
			})
			require.NotNil(t, published)
			var old oldHeartbeat
			require.NoError(t, json.Unmarshal([]byte(published.Payload), &old))
			require.Equal(t, oldHeartbeat{Node: "node", Version: "v3.10", Height: 12, Peers: 3,
				Topics: []string{"public"}, Timestamp: published.Timestamp}, old)
			if mode == "listed" {
				var decoded HeartbeatPayload
				require.NoError(t, json.Unmarshal([]byte(published.Payload), &decoded))
				require.Len(t, decoded.Services, 1)
				require.Equal(t, "/svc/service/", decoded.Services[0].Path)
				require.NotContains(t, published.Payload, "12345")
			} else {
				oldBytes, err := json.Marshal(old)
				require.NoError(t, err)
				require.Equal(t, string(oldBytes), published.Payload)
				baseline := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: string(oldBytes), TTL: 300, Timestamp: old.Timestamp, Pubkey: published.Pubkey}
				require.Equal(t, baseline.SigningDigest(), published.SigningDigest())
			}
			require.Equal(t, envelope.EgressPublicOK, store.OriginFor(published).Floor)
		})
	}
}
