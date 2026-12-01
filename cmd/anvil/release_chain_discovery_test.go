package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

func TestPublishedManifestCarriesDiscoveryMarkerAndPlanCountsIt(t *testing.T) {
	fixture := newPublishFixture(t, 2_000_000)
	var out bytes.Buffer
	if err := runReleasePublish(t.Context(), fixture.opts, &out, fixture.deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "discovery marker: 1 sat") || !strings.Contains(out.String(), "discovery address: "+config.DefaultReleaseDiscoveryAddress) {
		t.Fatalf("plan output omitted discovery cost or address:\n%s", out.String())
	}
	key := deriveJournalMACKey(fixture.fundingKey)
	defer wipeJournalBytes(key)
	journal, err := loadJournal(filepath.Join(fixture.opts.work, "publish-journal.json"), key)
	if err != nil {
		t.Fatal(err)
	}
	raw := fixture.source.txs[journal.ManifestTxid]
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromString(config.DefaultReleaseDiscoveryAddress)
	if err != nil {
		t.Fatal(err)
	}
	wantLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Outputs) != 2 || tx.Outputs[1].Satoshis != releasechain.DiscoveryMarkerSatoshis || !bytes.Equal(tx.Outputs[1].LockingScript.Bytes(), wantLock.Bytes()) {
		t.Fatalf("manifest outputs=%+v", tx.Outputs)
	}
}

func TestPublishDiscoveryAndExistingChainVerifierEndToEnd(t *testing.T) {
	fixture := newPublishFixture(t, 2_000_000)
	if err := runReleasePublish(t.Context(), fixture.opts, io.Discard, fixture.deps); err != nil {
		t.Fatal(err)
	}
	key := deriveJournalMACKey(fixture.fundingKey)
	defer wipeJournalBytes(key)
	journal, err := loadJournal(filepath.Join(fixture.opts.work, "publish-journal.json"), key)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(tag string, checksums, signature []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, signature, []*ec.PublicKey{fixture.releaseKey.PubKey()})
	}
	report, err := releasechain.DiscoverRelease(t.Context(), fixture.opts.discoveryAddress, "v3.6.0", singleHistory{journal.ManifestTxid}, fixture.source, verify)
	if err != nil || report.Status != releasechain.DiscoveryStatusSelected || report.ManifestTxid != journal.ManifestTxid {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	manifest, _, err := fetchVerifiedManifest(t.Context(), report.ManifestTxid, chainVerifyDeps{fetcher: fixture.source, verify: verify})
	if err != nil || manifest.Tag != fixture.opts.tag {
		t.Fatalf("manifest=%+v err=%v", manifest, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublishMiningFeePolicy(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/policy" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"policy":{"miningFee":{"satoshis":7,"bytes":250}}}`)), Header: make(http.Header)}, nil
	})}
	endpoints := []config.BroadcasterConfig{{Kind: txrelay.BroadcasterARC, URL: "https://arc.invalid"}}
	rate, source := choosePublishRate(context.Background(), 0, endpoints, client)
	if rate != 28 || !strings.Contains(source, "policy") {
		t.Fatalf("rate=%d source=%q", rate, source)
	}
	rate, source = choosePublishRate(context.Background(), 0, []config.BroadcasterConfig{{Kind: txrelay.BroadcasterWhatsOnChain, URL: "https://woc.invalid"}}, client)
	if rate != fallbackPublishRate || !strings.Contains(source, "fallback") {
		t.Fatalf("fallback rate=%d source=%q", rate, source)
	}
}
