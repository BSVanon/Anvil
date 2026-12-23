package main

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestAdvertRevokeReachesChosenPublicationTracker(t *testing.T) {
	f := newAdvertAdminFixture(t)
	cfg := &config.Config{}
	cfg.Node.PublicURL, cfg.Node.DataDir = f.adv.HostingURL, f.ops.DataDir
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.NamedPeers = []string{"https://named.invalid"}
	cfg.Overlay.PublishTopics = []string{"tm_ship"}
	cfg.Overlay.SHIPTrackers = []string{"https://ship-tracker.invalid", "https://ship2-tracker.invalid"}
	cfg.Overlay.SLAPTrackers = []string{"https://slap-tracker.invalid"}
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	p, verify, _ := newAdvertPosterFixture(t, cfg.Node.DataDir, funding)
	f.adv.Wallet = funding.wallet.Wallet()
	f.adv.Automatic = openAutomaticAdverts(cfg.Node.DataDir, p, funding.wallet, funding.key, verify)
	var deliveries, targets []string
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		if (r.URL.Host != "ship-tracker.invalid" && r.URL.Host != "ship2-tracker.invalid") || r.URL.Path != "/submit" || r.Header.Get("X-Topics") != `["tm_ship"]` {
			t.Fatalf("unexpected tracker request: %s %q", r.URL, r.Header.Get("X-Topics"))
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		_, _, id, err := transaction.ParseBeef(raw)
		if err != nil || id == nil {
			t.Fatalf("no subject in tracker delivery: %v", err)
		}
		deliveries = append(deliveries, id.String())
		targets = append(targets, r.URL.Host)
		status := 200
		if len(deliveries) == 4 {
			status = 503
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(trackerSteak(r))), Header: make(http.Header), Request: r}, nil
	}))
	plan, missing := planPublishedTopics(f.eng, cfg.Overlay.PublishTopics)
	if len(missing) != 0 {
		t.Fatalf("missing chosen publication topics: %v", missing)
	}
	trackers := publicationDeliveryTrackers(cfg)
	// A named-peer engine leaves its ordinary propagation Advertiser unset.
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers); err != nil {
		t.Fatal(err)
	}
	if f.eng.Advertiser != nil || len(deliveries) != 2 {
		t.Fatalf("chosen publication delivered %v", deliveries)
	}
	mintID := deliveries[0]
	entry := automaticTestEntries(t, automaticAdvertActions(f.adv))[0]
	mint, err := transaction.NewTransactionFromBEEF(entry.Original.Signed)
	if err != nil {
		t.Fatal(err)
	}
	funding.mine(t, mint)
	mined, err := mint.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := funding.proofs.StoreBEEF(mined); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers); err != nil || p.Pending(entry.Key) {
		t.Fatalf("mint did not settle and release its advert output: %v", err)
	}
	manual, w := f.advertiser(t, funding.key, cfg.Node.PublicURL)
	rt := f.adminRuntime(t, newAdvertTestPoster(cfg.Node.DataDir), cfg)
	rt.wireAdminAdvertisements(manual.Wallet, w.actionState, nil)
	f.server = f.newServer(t, rt.advertOps, false)
	payload := map[string]any{"outpoints": []string{mintID + ".0"}}
	first := f.request(t, "POST", advertRevokePath, "127.0.0.1:1", advertTestToken, payload)
	revokeID := pendingAdvertID(t, first.Code, first.Body.Bytes())
	// Signed but not settled, the withdrawal is published nowhere yet.
	entries, err := p.Entries()
	i := slices.IndexFunc(entries, func(e nodepost.Entry) bool { return e.Original.TxID == revokeID })
	if err != nil || i < 0 || entries[i].LocalAdmitted || len(deliveries) != 2 {
		t.Fatalf("an unsettled withdrawal was published: %v, deliveries %v", err, deliveries)
	}
	settleAdvertEntries(t, cfg.Node.DataDir)
	if err := rt.advertOps.RetryDelivery(t.Context(), ""); err == nil {
		t.Fatal("the refusing tracker was not reported")
	}
	entries, err = p.Entries()
	i = slices.IndexFunc(entries, func(e nodepost.Entry) bool { return e.Original.TxID == revokeID })
	if err != nil || i < 0 || !entries[i].LocalAdmitted || len(entries[i].Trackers) != 2 ||
		!entries[i].Trackers[0].Delivered || entries[i].Trackers[1].Delivered || w.sendCalls != 0 {
		t.Fatalf("tracker refusal did not checkpoint only the successful delivery: %v", err)
	}
	assertNoLegacyAdvertFiles(t, cfg.Node.DataDir)
	restarted := f.adminRuntime(t, newAdvertTestPoster(cfg.Node.DataDir), cfg)
	restarted.wireAdminAdvertisements(manual.Wallet, w.actionState, nil)
	assertAdvertDone(t, cfg.Node.DataDir, revokeID)
	f.server = f.newServer(t, restarted.advertOps, false)
	second := f.request(t, "POST", advertRevokePath, "127.0.0.1:1", advertTestToken, payload)
	var reply api.AdvertRevokeResult
	if second.Code != 200 || json.Unmarshal(second.Body.Bytes(), &reply) != nil || reply.TxID != revokeID ||
		!reflect.DeepEqual(deliveries, []string{mintID, mintID, revokeID, revokeID, revokeID}) ||
		!reflect.DeepEqual(targets, []string{"ship-tracker.invalid", "ship2-tracker.invalid", "ship-tracker.invalid", "ship2-tracker.invalid", "ship2-tracker.invalid"}) || w.sendCalls != 0 {
		t.Fatalf("tracker deliveries = %v, wallet sends %d, retry %d %s", deliveries, w.sendCalls, second.Code, second.Body)
	}
}
