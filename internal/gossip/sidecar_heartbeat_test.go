package gossip

import (
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestProtectedSidecarHeartbeatKeepsExistingPublicationBoundary(t *testing.T) {
	for _, exposure := range []string{"private", "public"} {
		t.Run(exposure, func(t *testing.T) {
			f := newClassSendFixture(t, PeerClass{
				Name: "feed", ReceiveTopics: []string{"mesh:"}, SendTopics: []string{"mesh:"},
				Exposure: exposure, RatePerSec: 5, RateBurst: 50,
			})
			const topic = "mesh:heartbeat"
			env := f.signedEnvelope(t, topic)
			old := *env
			env.Payload = `{"services":[{"name":"service"}]}`
			env.Sign(f.localKey)
			origin := envelope.MemberOrigin()
			require.NoError(t, f.manager.store.IngestFrom(env, origin))
			policy := NewPublicationPolicy(PublicationPolicyConfig{Closed: true, LocalIdentity: env.Pubkey})
			for _, published := range []PublicationPolicy{
				policy, NewPublicationPolicy(PublicationPolicyConfig{Manager: f.manager}),
			} {
				require.True(t, published.PublicEnvelopeAllowed(&old, origin))
				require.False(t, published.PublicEnvelopeAllowed(env, origin))
			}
			f.manager.BroadcastHeartbeat(env)
			select {
			case <-f.received:
				require.Equal(t, "private", exposure)
			default:
				require.Equal(t, "public", exposure)
			}
		})
	}
}

func TestPreviouslySignedLocalServiceHeartbeatBlockedFromPublicClass(t *testing.T) {
	const topic = "mesh:heartbeat"
	for _, path := range []string{"push", "relay", "catch-up"} {
		t.Run(path, func(t *testing.T) {
			f := newClassSendFixture(t, PeerClass{
				Name: "feed", SendTopics: []string{topic}, ReceiveTopics: []string{topic},
				Exposure: "public", RatePerSec: 5, RateBurst: 50,
			})
			manager := f.manager
			previous := f.signedEnvelope(t, topic)
			previous.Payload = `{"services":[{"name":"worker","description":"","path":"/svc/worker/","methods":["GET"],"auth":"none","price_sats":0}]}`
			previous.Sign(f.localKey)
			require.Len(t, previous.HeartbeatAdvertisements(), 1)
			require.NoError(t, manager.store.IngestFrom(previous, envelope.LocalOrigin()))
			member, err := ec.NewPrivateKey()
			require.NoError(t, err)
			memberID := hex.EncodeToString(member.PubKey().Compressed())
			manager.allowlist.closed = true
			manager.allowlist.set = map[string]struct{}{memberID: {}}
			require.Equal(t, envelope.EgressPublicOK, manager.store.OriginFor(previous).Floor)

			if path == "catch-up" {
				require.NoError(t, manager.onDataRequest(f.classID, f.classKey.PubKey(), json.RawMessage(`{"topic":"mesh:heartbeat"}`)))
				select {
				case raw := <-f.received:
					msg, err := Decode(raw)
					require.NoError(t, err)
					require.Equal(t, MsgDataResponse, msg.Type)
					var response DataResponsePayload
					require.NoError(t, json.Unmarshal(msg.Data, &response))
					require.Empty(t, response.Envelopes, "catch-up returned the old advertisement")
				default:
					t.Fatal("no catch-up response")
				}
				return
			}
			send := func(env *envelope.Envelope) {
				if path == "push" {
					manager.BroadcastHeartbeat(env)
					return
				}
				// The retained local copy keeps its original public provenance
				// when it is heard back from a member after closing the mesh.
				raw, err := env.Marshal()
				require.NoError(t, err)
				result, err := manager.onDataAfterClassRate(memberID, raw, true)
				require.NoError(t, err)
				require.Equal(t, dataAccepted, result)
				require.Equal(t, envelope.EgressPublicOK, manager.store.OriginFor(env).Floor)
			}
			send(previous)
			select {
			case <-f.received:
				t.Fatalf("%s sent the old advertisement to a public class", path)
			default:
			}
			plain := f.signedEnvelope(t, topic)
			require.NoError(t, manager.store.IngestFrom(plain, envelope.LocalOrigin()))
			send(plain)
			select {
			case <-f.received:
			default:
				t.Fatalf("%s did not deliver the plain heartbeat", path)
			}
		})
	}
}
