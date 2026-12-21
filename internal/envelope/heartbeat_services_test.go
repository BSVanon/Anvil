package envelope

import (
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestEphemeralHeartbeatDiscardsOversizedServicesIndependently(t *testing.T) {
	const ad = `{"name":"sample","path":"/svc/sample/","auth":"none","price_sats":0,"methods":["GET"]}`
	for name, service := range map[string]string{
		"shape":   `{"unexpected":true}`,
		"bytes":   `["` + strings.Repeat("x", 20<<10) + `"]`,
		"entries": "[" + strings.Repeat(ad+",", 16) + ad + "]",
		"methods": "[" + strings.Replace(ad, `"GET"`, strings.Repeat(`"GET",`, 1000)+`"POST"`, 1) + "]",
	} {
		t.Run(name, func(t *testing.T) {
			store, err := NewStore(t.TempDir(), 3600, 65536)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			key, err := ec.NewPrivateKey()
			require.NoError(t, err)
			hb := &Envelope{Type: "data", Topic: "mesh:heartbeat", TTL: 300, Timestamp: time.Now().Unix(),
				Payload: `{"height":12,"demand":{"topic":3},"services":` + service + `}`}
			hb.Sign(key)
			require.NoError(t, store.Ingest(hb))
			got, err := store.QueryExactTopic(hb.Topic, 1)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Empty(t, got[0].HeartbeatAdvertisements())
			require.Equal(t, hb.SigningDigest(), got[0].SigningDigest())
			require.Equal(t, hb.Payload, got[0].Payload)
		})
	}
}
