package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type publicationRoundTripper func(*http.Request) (*http.Response, error)

func (f publicationRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestPublicationDeliveryTrackersIgnoreNamedPeersAndUseDefaults(t *testing.T) {
	cfg := &config.Config{}
	cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"}
	cfg.Overlay.SHIPTrackers = []string{"https://ship.invalid"}
	cfg.Overlay.SLAPTrackers = []string{"https://slap.invalid"}
	got := publicationDeliveryTrackers(cfg)
	if want := []string{"https://ship.invalid"}; !reflect.DeepEqual(got.forProtocol(overlay.ProtocolSHIP), want) {
		t.Fatalf("configured SHIP publication trackers = %v, want %v", got.ship, want)
	}
	if want := []string{"https://slap.invalid"}; !reflect.DeepEqual(got.forProtocol(overlay.ProtocolSLAP), want) {
		t.Fatalf("configured SLAP publication trackers = %v, want %v", got.slap, want)
	}
	cfg.Overlay.SHIPTrackers, cfg.Overlay.SLAPTrackers = nil, nil
	got = publicationDeliveryTrackers(cfg)
	if len(got.ship) != len(lookup.DEFAULT_SLAP_TRACKERS) || len(got.slap) != len(lookup.DEFAULT_SLAP_TRACKERS) {
		t.Fatalf("default publication trackers = %v", got)
	}
	for _, named := range cfg.Overlay.NamedPeers {
		for _, tracker := range append(append([]string(nil), got.ship...), got.slap...) {
			if tracker == named {
				t.Fatalf("named peer %q used as public tracker", named)
			}
		}
	}
}

func TestPublishedAdvertisementsPostToProtocolTrackersOverTLS(t *testing.T) {
	var mu sync.Mutex
	seen := make([]string, 0, 2)
	tracker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, trackerSteakFor(raw, r.Header.Get("X-Topics")))
	}))
	t.Cleanup(tracker.Close)
	netguard.SetRoundTripperForTest(t, tracker.Client().Transport)
	trackers := publicationTrackers{ship: []string{tracker.URL + "/ship"}, slap: []string{tracker.URL + "/slap"}}
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		topic := "tm_ship"
		if protocol == overlay.ProtocolSLAP {
			topic = "tm_slap"
		}
		beef, _ := admissionBEEF(t, admissionAdvert{protocol, "tm_example"})
		for _, endpoint := range trackers.forProtocol(protocol) {
			if err := publishAdvertisementToTracker(context.Background(), overlay.TaggedBEEF{Beef: beef, Topics: []string{topic}}, endpoint); err != nil {
				t.Fatal(err)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(seen, []string{"/ship/submit", "/slap/submit"}) {
		t.Fatalf("requests = %v", seen)
	}
}

func TestPublishedAdvertisementTreatsAlreadyKnownAsDelivered(t *testing.T) {
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusConflict,
			Body:       io.NopCloser(strings.NewReader("transaction already known")),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	}))
	err := publishAdvertisementToTracker(context.Background(), overlay.TaggedBEEF{Beef: []byte{1}, Topics: []string{"tm_ship"}}, "https://tracker.invalid")
	if err != nil {
		t.Fatal(err)
	}
}

type legacyRecordingAdvertiser struct {
	current map[overlay.Protocol][]*advertiser.Advertisement
	created []*advertiser.AdvertisementData
	revoked []*advertiser.Advertisement
}

var errGoldenStop = errors.New("golden recorder stops before submit")

func (a *legacyRecordingAdvertiser) CreateAdvertisements(items []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	a.created = append(a.created, items...)
	return overlay.TaggedBEEF{}, errGoldenStop
}

func (a *legacyRecordingAdvertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*advertiser.Advertisement, error) {
	return a.current[protocol], nil
}

func (a *legacyRecordingAdvertiser) RevokeAdvertisements(items []*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	a.revoked = append(a.revoked, items...)
	return overlay.TaggedBEEF{}, errGoldenStop
}

func (*legacyRecordingAdvertiser) ParseAdvertisement(*script.Script) (*advertiser.Advertisement, error) {
	return nil, errGoldenStop
}

func TestEmptyPublishTopicsRunsLegacyAdvertisementGolden(t *testing.T) {
	const domain = "https://node.invalid"
	recorder := &legacyRecordingAdvertiser{current: map[overlay.Protocol][]*advertiser.Advertisement{
		overlay.ProtocolSHIP: {
			{Protocol: overlay.ProtocolSHIP, Domain: domain, TopicOrService: "tm_ship"},
			{Protocol: overlay.ProtocolSHIP, Domain: domain, TopicOrService: "tm_old"},
		},
		overlay.ProtocolSLAP: {
			{Protocol: overlay.ProtocolSLAP, Domain: domain, TopicOrService: "ls_old"},
		},
	}}
	eng := engine.NewEngine(&engine.Config{
		Managers: map[string]engine.TopicManager{
			"tm_ship": stubTopicManager{}, "tm_slap": stubTopicManager{}, "tm_keep": stubTopicManager{},
		},
		LookupServices: map[string]engine.LookupService{"ls_keep": publicationLookup{}},
		HostingURL:     domain,
		Advertiser:     recorder,
	})
	if err := eng.SyncAdvertisements(context.Background()); err != nil {
		t.Fatal(err)
	}
	created := make([]string, 0, len(recorder.created))
	for _, item := range recorder.created {
		created = append(created, string(item.Protocol)+":"+item.TopicOrServiceName)
	}
	sort.Strings(created)
	if want := []string{"SHIP:tm_keep", "SHIP:tm_slap", "SLAP:ls_keep"}; !reflect.DeepEqual(created, want) {
		t.Fatalf("legacy created set = %v, want %v", created, want)
	}
	// Creation deliberately stops before submit, but legacy reconciliation still
	// reaches the one combined revocation call.
	revoked := make([]string, 0, len(recorder.revoked))
	for _, item := range recorder.revoked {
		revoked = append(revoked, string(item.Protocol)+":"+item.TopicOrService)
	}
	sort.Strings(revoked)
	if want := []string{"SHIP:tm_old", "SLAP:ls_old"}; !reflect.DeepEqual(revoked, want) {
		t.Fatalf("legacy revoked set = %v, want %v", revoked, want)
	}
}

func TestEmptyPublishTopicsKeepsLegacyAdvertiserGating(t *testing.T) {
	newEngine := func() *engine.Engine {
		return newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
	}
	newConfig := func() *config.Config {
		cfg := &config.Config{}
		cfg.Overlay.EnableGASPSync = true
		cfg.Overlay.SHIPTrackers = []string{"http://127.0.0.1:1"}
		cfg.Overlay.SLAPTrackers = []string{"http://127.0.0.1:1"}
		cfg.Node.PublicURL = "https://node.invalid"
		return cfg
	}
	for _, tc := range []struct {
		name           string
		configure      func(*config.Config)
		wantAdvertiser bool
	}{
		{"public", func(*config.Config) {}, true},
		{"closed", func(cfg *config.Config) { cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"} }, false},
		{"unlisted", func(cfg *config.Config) { cfg.Mesh.Unlisted = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, eng := newConfig(), newEngine()
			tc.configure(cfg)
			cancel := wireV3Federation(cfg, eng, nil, nil, nil, nil, newFederationTestWallet(t), newFederationTestLogger())
			t.Cleanup(cancel)
			if (eng.Advertiser != nil) != tc.wantAdvertiser {
				t.Fatalf("Advertiser enabled = %t, want %t", eng.Advertiser != nil, tc.wantAdvertiser)
			}
		})
	}
}

func TestPublishTopicsKeepsAdvertiserOnPublicNodeOnly(t *testing.T) {
	for _, tc := range []struct {
		name           string
		configure      func(*config.Config)
		wantAdvertiser bool
	}{
		{"public", func(*config.Config) {}, true},
		{"closed", func(cfg *config.Config) { cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"} }, false},
		{"unlisted", func(cfg *config.Config) { cfg.Mesh.Unlisted = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Overlay.EnableGASPSync = true
			cfg.Overlay.PublishTopics = []string{"tm_uhrp"}
			cfg.Overlay.SHIPTrackers = []string{"http://127.0.0.1:1"}
			cfg.Overlay.SLAPTrackers = []string{"http://127.0.0.1:1"}
			cfg.Node.PublicURL = "https://node.invalid"
			tc.configure(cfg)
			eng := newSyncConfigTestEngine([]string{"tm_ship", "tm_slap", "tm_uhrp"}, nil, nil)
			cancel := wireV3Federation(cfg, eng, nil, nil, nil, nil, newFederationTestWallet(t), newFederationTestLogger())
			t.Cleanup(cancel)
			if (eng.Advertiser != nil) != tc.wantAdvertiser {
				t.Fatalf("Advertiser enabled = %t, want %t", eng.Advertiser != nil, tc.wantAdvertiser)
			}
		})
	}
}

type publicationLookupResolver struct {
	trackers []string
	answer   *lookup.LookupAnswer
}

func (r *publicationLookupResolver) SLAPTrackers() []string { return r.trackers }
func (r *publicationLookupResolver) SetSLAPTrackers(trackers []string) {
	r.trackers = append([]string(nil), trackers...)
}
func (r *publicationLookupResolver) Query(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return r.answer, nil
}

// This socket test exercises both upstream paths gated by Engine.Advertiser:
// ordinary submit propagation and parsing SHIP records for GASP discovery.
func TestPublicPublishTopicsPreservesPropagationAndSHIPDiscovery(t *testing.T) {
	t.Run("submit propagation", func(t *testing.T) {
		var hits atomic.Int64
		tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(tracker.Close)
		eng, _ := newMemberSyncEngine(t, false)
		cfg := &config.Config{}
		cfg.Overlay.EnableGASPSync = true
		cfg.Overlay.PublishTopics = []string{memberSyncTestTopic}
		cfg.Overlay.SHIPTrackers = []string{tracker.URL}
		cfg.Overlay.SLAPTrackers = []string{tracker.URL}
		cfg.Node.PublicURL = "https://node.invalid"
		cancel := wireV3Federation(cfg, eng, nil, nil, nil, nil, newFederationTestWallet(t), newFederationTestLogger())
		cancel()
		tagged, _ := memberSyncTaggedBEEF(t)
		if _, err := eng.Submit(context.Background(), tagged, engine.SubmitModeCurrent, nil); err != nil {
			t.Fatal(err)
		}
		if hits.Load() == 0 {
			t.Fatal("public submit did not reach propagation lookup")
		}
	})

	t.Run("SHIP discovery", func(t *testing.T) {
		var hits atomic.Int64
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(peer.Close)
		wallet := newFederationTestWallet(t)
		lock, err := admintoken.NewOverlayAdminToken(wallet).Lock(context.Background(), overlay.ProtocolSHIP, peer.URL, "tm_ship")
		if err != nil {
			t.Fatal(err)
		}
		tx := transaction.NewTransaction()
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		body, err := beef.AtomicBytes(tx.TxID())
		if err != nil {
			t.Fatal(err)
		}
		// Synchronous and goroutine-free: a storage-backed engine, with the
		// Advertiser a public node gets in production, is fully configured
		// before the single StartGASPSync call. wireV3Federation is not used
		// here (TestPublishTopicsKeepsAdvertiserOnPublicNodeOnly covers it).
		eng, store := newMemberSyncEngine(t, false)
		eng.Advertiser = federation.NewAdvertiser(wallet, "https://node.invalid", nil, nil, store)
		eng.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
			Type:    lookup.AnswerTypeOutputList,
			Outputs: []*lookup.OutputListItem{{Beef: body, OutputIndex: 0}},
		}}
		eng.SyncConfiguration = map[string]engine.SyncConfiguration{
			"tm_ship": {Type: engine.SyncConfigurationSHIP},
		}
		_ = eng.StartGASPSync(context.Background())
		if hits.Load() == 0 {
			t.Fatal("SHIP advertisement was not parsed into a GASP peer")
		}
	})
}
