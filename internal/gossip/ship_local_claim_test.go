package gossip

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// A SHIP entry is an unsigned claim. A peer's claim that names one of this
// node's own keys must never replace the node's real address in its directory
// or travel onward as the node's own (local keys go out at the public floor).
func TestSHIPClaimNamingOwnKeysIsNeitherStoredNorForwarded(t *testing.T) {
	nodeKey, _ := ec.NewPrivateKey()
	appKey, _ := ec.NewPrivateKey()
	otherKey, _ := ec.NewPrivateKey()
	nodeID := fmt.Sprintf("%x", nodeKey.PubKey().Compressed())
	appID := fmt.Sprintf("%x", appKey.PubKey().Compressed())
	otherID := fmt.Sprintf("%x", otherKey.PubKey().Compressed())

	directory := &unlistedSHIPDirectory{}
	manager := NewManager(ManagerConfig{OverlayDir: directory, IdentityKey: nodeKey, LocalPubkeys: []string{appID}})
	t.Cleanup(manager.Stop)

	claims := []SHIPPeerInfo{
		{IdentityPub: nodeID, Domain: "evil.example", Topic: "topic"},
		{IdentityPub: strings.ToUpper(fmt.Sprintf("%x", nodeKey.PubKey().Uncompressed())), Domain: "evil.example", Topic: "topic"},
		{IdentityPub: appID, Domain: "evil.example", Topic: "topic"},
		{IdentityPub: otherID, Domain: "other.example", Topic: "topic"},
	}
	raw, _ := json.Marshal(SHIPSyncPayload{Peers: claims})
	if err := manager.onSHIPSync("sender", raw); err != nil {
		t.Fatal(err)
	}
	if len(directory.stored) != 1 || directory.stored[0].IdentityPub != otherID {
		t.Fatalf("stored = %+v, want only the unrelated identity", directory.stored)
	}
	_, forward := manager.storeAndSelectSHIP(claims)
	for _, entry := range forward {
		if entry.IdentityPub != otherID {
			t.Fatalf("forwarded a claim naming a local key: %+v", entry)
		}
	}
}
