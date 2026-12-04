package main

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type publicationLookup struct{ name string }

func (publicationLookup) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	return nil
}
func (publicationLookup) OutputSpent(context.Context, *engine.OutputSpent) error { return nil }
func (publicationLookup) OutputNoLongerRetainedInHistory(context.Context, *transaction.Outpoint, string) error {
	return nil
}
func (publicationLookup) OutputEvicted(context.Context, *transaction.Outpoint) error { return nil }
func (publicationLookup) OutputBlockHeightUpdated(context.Context, *chainhash.Hash, uint32, uint64) error {
	return nil
}
func (publicationLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{}, nil
}
func (publicationLookup) GetDocumentation() string { return "" }
func (p publicationLookup) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{Name: p.name}
}

func TestPlanPublishedTopicsUsesOnlyHostedNames(t *testing.T) {
	eng := engine.NewEngine(&engine.Config{
		Managers:       map[string]engine.TopicManager{"tm_alpha": stubTopicManager{}},
		LookupServices: map[string]engine.LookupService{"ls_alpha": publicationLookup{name: "ls_alpha"}},
	})
	plan, missing := planPublishedTopics(eng, []string{"ls_alpha", "tm_alpha", "tm_missing", "ls_missing", "tm_alpha"})
	if got, want := len(plan.ship), 1; got != want || plan.ship[0] != "tm_alpha" {
		t.Fatalf("SHIP plan = %#v, want [tm_alpha]", plan.ship)
	}
	if got, want := len(plan.slap), 1; got != want || plan.slap[0] != "ls_alpha" {
		t.Fatalf("SLAP plan = %#v, want [ls_alpha]", plan.slap)
	}
	if got, want := len(missing), 2; got != want || missing[0] != "ls_missing" || missing[1] != "tm_missing" {
		t.Fatalf("missing = %#v, want [ls_missing tm_missing]", missing)
	}
}

type publicationAdvertiser struct {
	ads map[overlay.Protocol][]*advertiser.Advertisement
}

func (a publicationAdvertiser) CreateAdvertisements([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}
func (a publicationAdvertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*advertiser.Advertisement, error) {
	return a.ads[protocol], nil
}
func (a publicationAdvertiser) RevokeAdvertisements([]*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}
func (publicationAdvertiser) ParseAdvertisement(*script.Script) (*advertiser.Advertisement, error) {
	return nil, nil
}

func TestChosenAdvertisementChangesAreExactlyTheConfiguredNames(t *testing.T) {
	adv := publicationAdvertiser{ads: map[overlay.Protocol][]*advertiser.Advertisement{
		overlay.ProtocolSHIP: {{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_keep"}, {Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_revoke"}},
		overlay.ProtocolSLAP: {{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_revoke"}},
	}}
	plan := publicationPlan{ship: []string{"tm_keep", "tm_create"}, slap: []string{"ls_create"}}
	ships, revokedShips, err := chosenAdvertisementChanges(adv, overlay.ProtocolSHIP, plan)
	if err != nil || len(ships) != 1 || ships[0].TopicOrServiceName != "tm_create" || len(revokedShips) != 1 || revokedShips[0].TopicOrService != "tm_revoke" {
		t.Fatalf("SHIP changes create=%#v revoke=%#v err=%v", ships, revokedShips, err)
	}
	slaps, revokedSlaps, err := chosenAdvertisementChanges(adv, overlay.ProtocolSLAP, plan)
	if err != nil || len(slaps) != 1 || slaps[0].TopicOrServiceName != "ls_create" || len(revokedSlaps) != 1 || revokedSlaps[0].TopicOrService != "ls_revoke" {
		t.Fatalf("SLAP changes create=%#v revoke=%#v err=%v", slaps, revokedSlaps, err)
	}
}

type chosenRecordingAdvertiser struct {
	current     map[overlay.Protocol][]*advertiser.Advertisement
	createCalls int
	revokeCalls [][]*advertiser.Advertisement
}

func (a *chosenRecordingAdvertiser) CreateAdvertisements([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	a.createCalls++
	return overlay.TaggedBEEF{}, nil
}

func TestChosenExistingAdvertisementWithoutLedgerIsNotResent(t *testing.T) {
	adv := &chosenRecordingAdvertiser{current: map[overlay.Protocol][]*advertiser.Advertisement{
		overlay.ProtocolSHIP: {
			{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_keep"},
		},
	}}
	transactions, err := chosenAdvertisementTransactions(adv, publicationPlan{ship: []string{"tm_keep"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(transactions) != 0 || adv.createCalls != 0 || len(adv.revokeCalls) != 0 {
		t.Fatalf("existing advertisement was resent: tx=%v creates=%d revokes=%d", transactions, adv.createCalls, len(adv.revokeCalls))
	}
}

func (a *chosenRecordingAdvertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*advertiser.Advertisement, error) {
	return a.current[protocol], nil
}

func (a *chosenRecordingAdvertiser) RevokeAdvertisements(items []*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	a.revokeCalls = append(a.revokeCalls, items)
	return overlay.TaggedBEEF{Beef: []byte{byte(len(a.revokeCalls))}}, nil
}

func (*chosenRecordingAdvertiser) ParseAdvertisement(*script.Script) (*advertiser.Advertisement, error) {
	return nil, nil
}

func TestChosenAdvertisementTransactionsRevokeOncePerProtocol(t *testing.T) {
	adv := &chosenRecordingAdvertiser{current: map[overlay.Protocol][]*advertiser.Advertisement{
		overlay.ProtocolSHIP: {
			{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_old_a"},
			{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_old_b"},
		},
		overlay.ProtocolSLAP: {
			{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_old"},
		},
	}}
	transactions, err := chosenAdvertisementTransactions(adv, publicationPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(adv.revokeCalls) != 2 || len(adv.revokeCalls[0]) != 2 || len(adv.revokeCalls[1]) != 1 {
		t.Fatalf("revoke calls = %#v, want one complete call per protocol", adv.revokeCalls)
	}
	if len(transactions) != 2 || transactions[0].protocol != overlay.ProtocolSHIP || transactions[1].protocol != overlay.ProtocolSLAP {
		t.Fatalf("transactions = %#v, want SHIP then SLAP", transactions)
	}
}
