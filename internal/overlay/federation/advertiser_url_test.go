package federation

import (
	"context"
	"errors"
	"testing"

	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type countingAdvertWallet struct {
	wallet.Interface
	calls int
}

func (w *countingAdvertWallet) GetPublicKey(context.Context, wallet.GetPublicKeyArgs, string) (*wallet.GetPublicKeyResult, error) {
	w.calls++
	return nil, errors.New("wallet reached")
}

func TestCreateAdvertisementsRejectsUnadvertisableHostingURLBeforeWallet(t *testing.T) {
	data := []*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_alpha"}}
	for _, hostingURL := range []string{"http://1.2.3.4:9333", "https://h.example/path", "https://localhost", ""} {
		t.Run(hostingURL, func(t *testing.T) {
			wallet := &countingAdvertWallet{}
			advertiser := NewAdvertiser(wallet, hostingURL, nil, nil, nil)
			if _, err := advertiser.CreateAdvertisements(data); !errors.Is(err, ErrHostingURLNotAdvertisable) {
				t.Fatalf("CreateAdvertisements error = %v", err)
			}
			if wallet.calls != 0 {
				t.Fatalf("wallet calls = %d, want 0", wallet.calls)
			}
		})
	}
}

func TestCreateAdvertisementsAcceptsCanonicalHTTPSHostingURL(t *testing.T) {
	data := []*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_alpha"}}
	for _, hostingURL := range []string{"https://h.example", "https://h.example/"} {
		t.Run(hostingURL, func(t *testing.T) {
			wallet := &countingAdvertWallet{}
			advertiser := NewAdvertiser(wallet, hostingURL, nil, nil, nil)
			_, err := advertiser.CreateAdvertisements(data)
			if errors.Is(err, ErrHostingURLNotAdvertisable) {
				t.Fatalf("canonical HTTPS URL was refused: %v", err)
			}
			if wallet.calls == 0 {
				t.Fatal("canonical HTTPS URL did not reach the wallet mint path")
			}
		})
	}
}
