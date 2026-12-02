package legacyshim_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

func TestLegacyListTopicsAndServices(t *testing.T) {
	url := newShimServer(t)
	resp, err := http.Get(url + "/overlay/topics")
	if err != nil {
		t.Fatalf("GET topics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("topics status %d", resp.StatusCode)
	}
	var topicsMap map[string]map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&topicsMap); err != nil {
		t.Fatalf("decode topics: %v", err)
	}
	for _, want := range []string{
		topics.UHRPTopicName, topics.UMPTopicName, topics.IdentityTopicName,
		topics.KVStoreTopicName, topics.MessageBoxTopicName,
	} {
		if _, ok := topicsMap[want]; !ok {
			t.Fatalf("missing topic %q in legacy /overlay/topics response", want)
		}
	}

	resp2, err := http.Get(url + "/overlay/services")
	if err != nil {
		t.Fatalf("GET services: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("services status %d", resp2.StatusCode)
	}
	var svcMap map[string]map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&svcMap); err != nil {
		t.Fatalf("decode services: %v", err)
	}
	for _, want := range []string{
		topics.UHRPLookupServiceName, topics.UMPLookupServiceName, topics.IdentityLookupServiceName,
		topics.KVStoreLookupServiceName, topics.MessageBoxLookupServiceName,
	} {
		if _, ok := svcMap[want]; !ok {
			t.Fatalf("missing service %q in legacy /overlay/services response", want)
		}
	}
}

func TestLegacyListServices_TopicsFieldPresent(t *testing.T) {
	url := newShimServer(t)
	resp, err := http.Get(url + "/overlay/services")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var services map[string]struct {
		Documentation string         `json:"documentation"`
		Metadata      map[string]any `json:"metadata"`
		Topics        []string       `json:"topics"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&services); err != nil {
		t.Fatalf("decode: %v", err)
	}
	wantTopics := map[string]string{
		topics.UHRPLookupServiceName:       topics.UHRPTopicName,
		topics.UMPLookupServiceName:        topics.UMPTopicName,
		topics.IdentityLookupServiceName:   topics.IdentityTopicName,
		topics.KVStoreLookupServiceName:    topics.KVStoreTopicName,
		topics.MessageBoxLookupServiceName: topics.MessageBoxTopicName,
	}
	for service, wantTopic := range wantTopics {
		entry, ok := services[service]
		if !ok {
			t.Fatalf("service %q missing from /overlay/services", service)
		}
		if len(entry.Topics) != 1 || entry.Topics[0] != wantTopic {
			t.Fatalf("service %q topics = %v, want [%s]", service, entry.Topics, wantTopic)
		}
	}
}

func TestBuiltinServiceTopics_MapsAllFiveServices(t *testing.T) {
	mapping := legacyshim.BuiltinServiceTopics()
	wants := map[string]string{
		topics.UHRPLookupServiceName:       topics.UHRPTopicName,
		topics.UMPLookupServiceName:        topics.UMPTopicName,
		topics.IdentityLookupServiceName:   topics.IdentityTopicName,
		topics.KVStoreLookupServiceName:    topics.KVStoreTopicName,
		topics.MessageBoxLookupServiceName: topics.MessageBoxTopicName,
	}
	for service, wantTopic := range wants {
		got, ok := mapping[service]
		if !ok {
			t.Fatalf("BuiltinServiceTopics missing %q", service)
		}
		if len(got) != 1 || got[0] != wantTopic {
			t.Fatalf("BuiltinServiceTopics[%q] = %v, want [%s]", service, got, wantTopic)
		}
	}
}

func TestBuiltinParsers_CoverParserBackedServices(t *testing.T) {
	parsers := legacyshim.BuiltinParsers()
	if _, ok := parsers[topics.UHRPLookupServiceName]; !ok {
		t.Fatalf("BuiltinParsers missing %q", topics.UHRPLookupServiceName)
	}
}
