package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

type nameDiscoveryTracker struct {
	publicationLookupResolver
	queries []string
}

func (r *nameDiscoveryTracker) Query(_ context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	var query struct{ Topics []string }
	if err := json.Unmarshal(question.Query, &query); err != nil {
		return nil, err
	}
	r.queries = append(r.queries, query.Topics...)
	return r.answer, nil
}

func TestSHIPDiscoverySkipsIneligibleHostedName(t *testing.T) {
	const invalidTopic, peerURL = "tm_x1", "https://peer.invalid"
	seed := newAdvertSeed(t)
	publisher := seed.node(peerURL, nil)
	advert, err := publisher.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_other"}})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := publisher.IdentityKeyHex(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	answer := &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{{Beef: advert.Beef}}}
	for _, scope := range []string{config.GASPPeersSHIP, config.GASPPeersMesh} {
		t.Run(scope, func(t *testing.T) {
			eng, _ := newMemberSyncEngine(t, false)
			eng.RegisterTopicManager(invalidTopic, memberSyncTestManager{})
			tracker := &nameDiscoveryTracker{publicationLookupResolver: publicationLookupResolver{answer: answer}}
			eng.LookupResolver = tracker
			var localQueries []string
			ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
				scope:          scope,
				meshIdentities: func() map[string]struct{} { return map[string]struct{}{identity: {}} },
				shipHosts: func(_ context.Context, name string) ([]federation.SHIPHost, error) {
					localQueries = append(localQueries, name)
					return []federation.SHIPHost{{Domain: peerURL, IdentityKey: identity}}, nil
				},
			})
			var calls int
			client := &http.Client{Transport: publicationRoundTripper(func(_ *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"UTXOList":[]}`))}, nil
			})}
			eng.SyncConfiguration = map[string]engine.SyncConfiguration{invalidTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1}}
			peers, discoveryErr := discoverSHIPSyncPeers(ctx, eng, invalidTopic)
			syncErr := syncStandardPeersOnce(ctx, eng, client, newFederationTestLogger(), nil, newGASPSyncBackoff(60, 60))
			if discoveryErr != nil || syncErr != nil || len(peers) != 0 || calls != 0 || len(tracker.queries) != 0 || len(localQueries) != 0 {
				t.Errorf("ineligible discovery: peers=%v tracker=%v local=%v GASP=%d errors=%v / %v", peers, tracker.queries, localQueries, calls, discoveryErr, syncErr)
			}
			tracker.queries, localQueries = nil, nil
			peers, err = discoverSHIPSyncPeers(ctx, eng, memberSyncTestTopic)
			if err != nil || !slices.Equal(peers, []string{peerURL}) || !slices.Equal(localQueries, []string{memberSyncTestTopic}) {
				t.Errorf("canonical discovery: peers=%v local=%v err=%v", peers, localQueries, err)
			}
			if scope == config.GASPPeersSHIP && !slices.Equal(tracker.queries, []string{memberSyncTestTopic}) ||
				scope == config.GASPPeersMesh && len(tracker.queries) != 0 {
				t.Errorf("canonical tracker queries=%v", tracker.queries)
			}
		})
	}
}
