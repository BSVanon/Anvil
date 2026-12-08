package federation

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func hasNodeLabel(labels []string) bool {
	for _, label := range labels {
		if label == nodeaction.Label {
			return true
		}
	}
	return false
}

// The node's SHIP/SLAP issuance and revocation actions carry the node label,
// so the startup abort of the node's own unsigned actions finds them.
func TestAdvertiserActionsCarryTheNodeLabel(t *testing.T) {
	w := &recordingWallet{stubWallet: newStubWallet(t)}
	a := &Advertiser{Wallet: w, HostingURL: "https://node.test"}
	_, err := a.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_alpha"}})
	if !errors.Is(err, errCreateActionStub) || w.calls != 1 || !hasNodeLabel(w.lastArgs.Labels) {
		t.Fatalf("issuance: calls=%d labels=%v error=%v, want one call carrying the node label", w.calls, w.lastArgs.Labels, err)
	}
	w.lastArgs.Labels = nil
	ads := []*oa.Advertisement{{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: validFakeBEEFWithMarker(t, 1)}}
	_, err = a.RevokeAdvertisements(ads)
	if !errors.Is(err, errCreateActionStub) || w.calls != 2 || !hasNodeLabel(w.lastArgs.Labels) {
		t.Fatalf("revocation: calls=%d labels=%v error=%v, want a call carrying the node label", w.calls, w.lastArgs.Labels, err)
	}
}

func hasLabel(labels []string, want string) bool {
	for _, label := range labels {
		if label == want {
			return true
		}
	}
	return false
}

// A new advertisement carries the advert label next to the node label; a
// revocation carries the node label only.
func TestAdvertIssuanceCarriesTheAdvertLabelAndRevocationDoesNot(t *testing.T) {
	w := &recordingWallet{stubWallet: newStubWallet(t)}
	a := &Advertiser{Wallet: w, HostingURL: "https://node.test"}
	_, _ = a.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_alpha"}})
	if !hasLabel(w.lastArgs.Labels, nodeaction.Label) || !hasLabel(w.lastArgs.Labels, nodeaction.AdvertLabel) {
		t.Fatalf("issuance labels = %v, want the node label and the advert label", w.lastArgs.Labels)
	}
	w.lastArgs.Labels = nil
	ads := []*oa.Advertisement{{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_alpha", Beef: validFakeBEEFWithMarker(t, 1)}}
	_, _ = a.RevokeAdvertisements(ads)
	if !hasLabel(w.lastArgs.Labels, nodeaction.Label) || hasLabel(w.lastArgs.Labels, nodeaction.AdvertLabel) {
		t.Fatalf("revocation labels = %v, want the node label only", w.lastArgs.Labels)
	}
}
