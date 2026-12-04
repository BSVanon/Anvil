package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func bondStatusServer(t *testing.T, minimum int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"bond":{"min_sats":%d}}`, minimum)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPeerBondRequirementUsesLargestConfiguredSeedOrPeer(t *testing.T) {
	low := bondStatusServer(t, 1000)
	middle := bondStatusServer(t, 3000)
	high := bondStatusServer(t, 5000)
	cfg := &config.Config{}
	cfg.Mesh.Seeds = []string{low.URL + "/mesh"}
	cfg.Mesh.Classes = []config.MeshClassConfig{{Name: "configured", Peers: []string{middle.URL + "/mesh"}}}
	cfg.Peers.Seeds = []string{low.URL}
	cfg.Overlay.NamedPeers = []string{high.URL + "/overlay"}

	largest, checked, unreached := peerBondRequirement(cfg)
	if largest != 5000 || checked != 3 || unreached != 0 {
		t.Fatalf("requirement=%d checked=%d unreached=%d", largest, checked, unreached)
	}
}

func TestBasketSatoshisSumsEveryBondOutput(t *testing.T) {
	answer := walletOutputsAnswer{}
	answer.Outputs = append(answer.Outputs,
		struct {
			Satoshis  uint64 `json:"satoshis"`
			Spendable bool   `json:"spendable"`
			Outpoint  string `json:"outpoint"`
		}{Satoshis: 20},
		struct {
			Satoshis  uint64 `json:"satoshis"`
			Spendable bool   `json:"spendable"`
			Outpoint  string `json:"outpoint"`
		}{Satoshis: 30},
	)
	if got := basketSatoshis(answer); got != 50 {
		t.Fatalf("bond held=%d, want 50", got)
	}
}
