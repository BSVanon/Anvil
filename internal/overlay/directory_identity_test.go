package overlay

import (
	"fmt"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestRemoveSHIPPeerByIdentityNormalizesAliases(t *testing.T) {
	directory := tmpDirectory(t)
	key, _ := ec.NewPrivateKey()
	canonical := fmt.Sprintf("%x", key.PubKey().Compressed())
	alias := strings.ToUpper(fmt.Sprintf("%x", key.PubKey().Uncompressed()))
	if err := directory.AddSHIPPeerFromGossip(alias, "peer.invalid", "peer", "1", "topic"); err != nil {
		t.Fatal(err)
	}
	directory.RemoveSHIPPeerByIdentity(canonical)
	entries, err := directory.LookupSHIPByTopic("topic")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("normalized purge retained entries: %+v", entries)
	}
}
