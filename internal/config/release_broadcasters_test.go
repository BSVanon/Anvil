package config

import (
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

// Release publishing without a node file uses the list an empty node
// configuration gets, in the node's order.
func TestDefaultBroadcastersMatchAnEmptyNodeConfig(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := DefaultBroadcasters()
	if !reflect.DeepEqual(got, cfg.ARC.Broadcasters) {
		t.Fatalf("DefaultBroadcasters = %+v, want the empty config's %+v", got, cfg.ARC.Broadcasters)
	}
	want := []BroadcasterConfig{
		{Kind: txrelay.BroadcasterARC, URL: defaultARCURL},
		{Kind: txrelay.BroadcasterBSVBroadcaster, URL: defaultBSVBroadcasterURL},
		{Kind: txrelay.BroadcasterWhatsOnChain, URL: defaultWhatsOnChainURL},
		{Kind: txrelay.BroadcasterBitails, URL: defaultBitailsURL},
		{Kind: txrelay.BroadcasterBananaBlocks, URL: defaultBananaBlocksURL},
	}
	if len(got) != len(want) {
		t.Fatalf("DefaultBroadcasters has %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Kind != want[i].Kind || got[i].URL != want[i].URL || got[i].APIKey != "" {
			t.Fatalf("entry %d = %+v, want kind %q at %q with no key", i, got[i], want[i].Kind, want[i].URL)
		}
	}
	got[0].URL = "https://changed.invalid"
	if DefaultBroadcasters()[0].URL != defaultARCURL {
		t.Fatal("DefaultBroadcasters returned shared storage")
	}
}
