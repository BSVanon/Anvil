package main

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func bondStatusTLSServer(t *testing.T, minimum int) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"bond":{"min_sats":%d}}`, minimum)
	}))
	t.Cleanup(server.Close)
	return server
}

// useBondProbeClient makes every bond probe use client, which trusts a TLS
// test server and also speaks plain HTTP.
func useBondProbeClient(t *testing.T, client *http.Client) {
	t.Helper()
	previous := bondProbeClient
	bondProbeClient = func(string) *http.Client { return client }
	t.Cleanup(func() { bondProbeClient = previous })
}

func testPeerKeyHex(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(key.PubKey().Compressed())
}

// A class peer in its validated key@wss:// shape is probed at its status URL;
// a key-only class peer names no endpoint and is not probed.
func TestBondProbeReadsValidatedClassPeers(t *testing.T) {
	peer := bondStatusTLSServer(t, 4000)
	host := strings.TrimPrefix(peer.URL, "https://")
	cfg := &config.Config{}
	cfg.Mesh.Classes = []config.MeshClassConfig{{Name: "configured", Peers: []string{
		testPeerKeyHex(t) + "@wss://" + host + "/mesh",
		testPeerKeyHex(t),
	}}}
	for _, peerValue := range cfg.Mesh.Classes[0].Peers {
		if _, _, err := config.ParseMeshClassPeer(peerValue); err != nil {
			t.Fatalf("fixture %q is not a valid class peer: %v", peerValue, err)
		}
	}
	if apis := configuredBondAPIs(cfg); len(apis) != 1 || apis[0] != peer.URL {
		t.Fatalf("bond APIs=%q, want only %q", apis, peer.URL)
	}
	useBondProbeClient(t, peer.Client())
	largest, checked, unreached := peerBondRequirement(cfg)
	if largest != 4000 || checked != 1 || unreached != 0 {
		t.Fatalf("requirement=%d checked=%d unreached=%d", largest, checked, unreached)
	}
}

// Bond probes run together under one five-second deadline and read at most
// 64 KiB of each answer: a peer that answers late or too much counts as
// unreachable, and its requirement is not used.
func TestBondProbesCountSlowAndLargePeersUnreachable(t *testing.T) {
	slow := func() *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Second):
			}
			_, _ = fmt.Fprint(w, `{"bond":{"min_sats":9000}}`)
		}))
		t.Cleanup(server.Close)
		return server
	}
	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"bond":{"min_sats":8000},"pad":"%s"}`, strings.Repeat("x", 70<<10))
	}))
	t.Cleanup(large.Close)
	normal := bondStatusServer(t, 3000)
	cfg := &config.Config{}
	cfg.Mesh.Seeds = []string{slow().URL, slow().URL}
	cfg.Peers.Seeds = []string{large.URL, normal.URL}

	started := time.Now()
	largest, checked, unreached := peerBondRequirement(cfg)
	elapsed := time.Since(started)
	if largest != 3000 || checked != 1 || unreached != 3 {
		t.Fatalf("requirement=%d checked=%d unreached=%d, want 3000 from the one bounded answer", largest, checked, unreached)
	}
	if elapsed > 7*time.Second {
		t.Fatalf("bond probes took %v, want one five-second deadline for all of them", elapsed)
	}
}

// At most sixteen peers are probed, however many are configured.
func TestBondProbesStopAtSixteenPeers(t *testing.T) {
	var hits atomic.Int32
	cfg := &config.Config{}
	for i := 0; i < 20; i++ {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = fmt.Fprint(w, `{"bond":{"min_sats":1000}}`)
		}))
		t.Cleanup(server.Close)
		cfg.Peers.Seeds = append(cfg.Peers.Seeds, server.URL)
	}
	_, checked, unreached := peerBondRequirement(cfg)
	if hits.Load() != 16 || checked+unreached != 16 {
		t.Fatalf("probed %d peers (checked=%d unreached=%d), want 16", hits.Load(), checked, unreached)
	}
}
