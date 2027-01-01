package txsource_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type malformedDiscoveryProvider struct {
	txid string
}

func (p malformedDiscoveryProvider) ConfirmedHistory(context.Context, string, string, int) (txsource.ConfirmedHistoryPage, error) {
	return txsource.ConfirmedHistoryPage{Entries: []txsource.ConfirmedHistoryEntry{{Txid: p.txid, Height: 1}}}, nil
}

func (p malformedDiscoveryProvider) RoundTrip(*http.Request) (*http.Response, error) {
	body := strings.Repeat("0", releasechain.DiscoveryMaxCandidateBytes*2+1)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestBoundedRawFetchDiscoveryClassifiesMalformedHexAsMiss(t *testing.T) {
	fixture := malformedDiscoveryProvider{txid: strings.Repeat("0", 64)}
	netguard.SetRoundTripperForTest(t, fixture)
	providers, err := txsource.NewProvidersWithPolicies([]string{txsource.WhatsOnChain},
		txsource.URLOverrides{WhatsOnChain: "https://index.example"}, nil,
		txsource.Policies{txsource.WhatsOnChain: {Burst: 2}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = providers.FetchRawTxBounded(t.Context(), fixture.txid, releasechain.DiscoveryMaxCandidateBytes)
	if !errors.Is(err, txsource.ErrMiss) || errors.Is(err, txsource.ErrResponseTooLarge) {
		t.Errorf("bounded fetch error = %v, want ErrMiss", err)
	}
	result, err := releasechain.DiscoverRelease(t.Context(), "", "v3.8.0", fixture, providers,
		func(string, []byte, []byte) (*ec.PublicKey, error) {
			t.Fatal("malformed candidate reached signature verification")
			return nil, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.SkipCounts) != 1 || result.SkipCounts[releasechain.SkipFetchFailed] != 1 {
		t.Errorf("discovery skips = %v, want one SkipFetchFailed", result.SkipCounts)
	}
}
