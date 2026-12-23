package main

import (
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestOperatorOverlayHostsAreThePeersAndTrackersTheOperatorNamed(t *testing.T) {
	cfg, err := config.Parse([]byte(`
[overlay]
named_peers = [" HTTPS://Peer.Example/ ", "", "https://peer.example"]
ship_trackers = ["https://ship.example"]
slap_trackers = ["https://slap.example", "http://10.0.0.7:9333"]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://peer.example", "https://ship.example", "https://slap.example", "http://10.0.0.7:9333"}
	if got := operatorOverlayHosts(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("operatorOverlayHosts = %v, want %v", got, want)
	}
	empty, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := operatorOverlayHosts(empty); len(got) != 0 {
		t.Fatalf("default config names hosts %v; the compiled default trackers are public and need no entry", got)
	}
}
