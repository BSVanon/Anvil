package overlay

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// A protected entry refreshed through a public path must never be read back
// as the old protected entry paired with the new public floor.
func TestSHIPTopicLookupPairsEntryAndOriginFromOneSnapshot(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	const topic = "topic"
	for round := 0; round < 200; round++ {
		identity := fmt.Sprintf("02%064x", round+1)
		domain := fmt.Sprintf("node-%d.example", round)
		if err := directory.AddSHIPPeerFromGossipOrigin(identity, domain, "member-name", "1", topic, envelope.MemberOrigin()); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var mixed bool
		var wait sync.WaitGroup
		wait.Add(1)
		go func() {
			defer wait.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				entries, origins, err := directory.LookupSHIPByTopicWithPublicationOrigin(topic)
				if err != nil {
					continue
				}
				for index, entry := range entries {
					if entry.IdentityPub == identity && entry.NodeName == "member-name" && origins[index].Floor == envelope.EgressPublicOK {
						mixed = true
					}
				}
			}
		}()
		if err := directory.AddSHIPPeerFromGossipOrigin(identity, domain, "public-name", "2", topic, envelope.OpenOrigin()); err != nil {
			t.Fatal(err)
		}
		close(done)
		wait.Wait()
		if mixed {
			t.Fatalf("round %d: the protected entry was paired with the refreshed public floor", round)
		}
		entries, origins, err := directory.LookupSHIPByTopicWithPublicationOrigin(topic)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for index, entry := range entries {
			if entry.IdentityPub == identity {
				found = true
				if entry.NodeName != "public-name" || origins[index].Floor != envelope.EgressPublicOK || !origins[index].Retained {
					t.Fatalf("round %d: refreshed entry = %+v origin = %+v", round, entry, origins[index])
				}
			}
		}
		if !found {
			t.Fatalf("round %d: refreshed entry missing", round)
		}
	}
}

// The refresh is placed exactly between the entry read and its origin read. It
// must wait for the lookup, which then returns the protected entry with its
// own protected floor; a lookup that read the origin under a second lock would
// pair the old entry with the new public floor here.
func TestSHIPTopicLookupHoldsRefreshBetweenEntryAndOrigin(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	const topic, domain = "topic", "node.example"
	identity := fmt.Sprintf("02%064x", 7)
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, domain, "member-name", "1", topic, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	refreshed := make(chan error, 1)
	directory.shipLookupHook = func() {
		directory.shipLookupHook = nil
		go func() {
			refreshed <- directory.AddSHIPPeerFromGossipOrigin(identity, domain, "public-name", "2", topic, envelope.OpenOrigin())
		}()
		select {
		case err := <-refreshed:
			t.Errorf("refresh completed inside the lookup snapshot: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	entries, origins, err := directory.LookupSHIPByTopicWithPublicationOrigin(topic)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].NodeName != "member-name" || origins[0].Floor != envelope.EgressMembersOnly {
		t.Fatalf("lookup pair = %+v %+v, want the protected entry with its protected floor", entries, origins)
	}
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	entries, origins, err = directory.LookupSHIPByTopicWithPublicationOrigin(topic)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].NodeName != "public-name" || origins[0].Floor != envelope.EgressPublicOK {
		t.Fatalf("after refresh = %+v %+v", entries, origins)
	}
}
