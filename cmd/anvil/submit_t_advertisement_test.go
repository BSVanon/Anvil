package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func submitTLoopbackOnly(t *testing.T) {
	t.Helper()
	transport := netguard.LoopbackTransport(netguard.Options{})
	t.Cleanup(transport.CloseIdleConnections)
	guard := guardOutsideCallsThrough(t, transport)
	t.Cleanup(func() {
		guard.mu.Lock()
		defer guard.mu.Unlock()
		require.Empty(t, guard.refused, "TestSubmitT attempted a non-loopback connection")
	})
}

func submitTEmptyTracker(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/lookup" {
			t.Errorf("unexpected tracker request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"output-list","outputs":[]}`))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

type submitTRevocationAdvertiser struct {
	publicationAdvertiser
	stale  *advertiser.Advertisement
	tagged overlay.TaggedBEEF
}

func (a submitTRevocationAdvertiser) RevokeAdvertisements(ads []*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	if len(ads) != 1 || ads[0] != a.stale {
		return overlay.TaggedBEEF{}, errors.New("revocation did not select the stale fixture advertisement")
	}
	return a.tagged, nil
}

func submitTInstallRevocation(t *testing.T, eng *engine.Engine, parent *transaction.Transaction, tagged overlay.TaggedBEEF) {
	t.Helper()
	beef, err := parent.AtomicBEEF(false)
	require.NoError(t, err)
	stale := &advertiser.Advertisement{Protocol: overlay.ProtocolSHIP, Domain: eng.HostingURL, TopicOrService: "tm_stale", Beef: beef}
	ads := map[overlay.Protocol][]*advertiser.Advertisement{overlay.ProtocolSHIP: {stale}}
	for topic := range eng.ListTopicManagers() {
		ads[overlay.ProtocolSHIP] = append(ads[overlay.ProtocolSHIP], &advertiser.Advertisement{
			Protocol: overlay.ProtocolSHIP, Domain: eng.HostingURL, TopicOrService: topic,
		})
	}
	for service := range eng.ListLookupServiceProviders() {
		ads[overlay.ProtocolSLAP] = append(ads[overlay.ProtocolSLAP], &advertiser.Advertisement{
			Protocol: overlay.ProtocolSLAP, Domain: eng.HostingURL, TopicOrService: service,
		})
	}
	eng.Advertiser = submitTRevocationAdvertiser{publicationAdvertiser: publicationAdvertiser{ads: ads}, stale: stale, tagged: tagged}
}
